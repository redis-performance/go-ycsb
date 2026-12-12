package redis

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	hdr "github.com/HdrHistogram/hdrhistogram-go"
	"github.com/magiconair/properties"
	goredis "github.com/redis/go-redis/v9"
)

const (
	groupProp  = "redis.tls_groups"
	minProp    = "redis.tls_min_version"
	maxProp    = "redis.tls_max_version"
	suiteProp  = "redis.tls_expected_suite"
	resumeProp = "redis.tls_session_reuse"
	pctProp    = "redis.tls_percentiles"
)

func hasBenchmarkTLS(p *properties.Properties) bool {
	for _, k := range []string{groupProp, minProp, maxProp, suiteProp, resumeProp, pctProp} {
		if _, ok := p.Get(k); ok {
			return true
		}
	}
	return false
}

func configureBenchmarkTLS(p *properties.Properties, c *tls.Config) (*tls.Config, error) {
	for _, bound := range []struct {
		key   string
		value *uint16
	}{{minProp, &c.MinVersion}, {maxProp, &c.MaxVersion}} {
		if s, ok := p.Get(bound.key); ok {
			switch s {
			case "TLSv1.2":
				*bound.value = tls.VersionTLS12
			case "TLSv1.3":
				*bound.value = tls.VersionTLS13
			default:
				return nil, fmt.Errorf("invalid %s %q", bound.key, s)
			}
		}
	}
	if c.MaxVersion != 0 && c.MinVersion > c.MaxVersion {
		return nil, fmt.Errorf("%s exceeds %s", minProp, maxProp)
	}
	g, groupSet := p.Get(groupProp)
	suite, suiteSet := p.Get(suiteProp)
	if groupSet || suiteSet {
		if c.InsecureSkipVerify {
			return nil, fmt.Errorf("strict TLS benchmarks require certificate verification")
		}
		if (c.MinVersion != 0 && c.MinVersion != tls.VersionTLS13) || (c.MaxVersion != 0 && c.MaxVersion != tls.VersionTLS13) {
			return nil, fmt.Errorf("group and suite benchmarks require exact TLSv1.3")
		}
		c.MinVersion, c.MaxVersion = tls.VersionTLS13, tls.VersionTLS13
	}
	if groupSet {
		switch g {
		case "X25519":
			c.CurvePreferences = []tls.CurveID{tls.X25519}
		case "X25519MLKEM768":
			c.CurvePreferences = []tls.CurveID{tls.X25519MLKEM768}
		default:
			return nil, fmt.Errorf("%s requires one supported group, got %q", groupProp, g)
		}
	}
	if suiteSet && !slices.Contains([]string{"TLS_AES_128_GCM_SHA256", "TLS_AES_256_GCM_SHA384", "TLS_CHACHA20_POLY1305_SHA256"}, suite) {
		return nil, fmt.Errorf("invalid %s %q", suiteProp, suite)
	}
	r := propReader{p: p}
	if r.bool(resumeProp, false) {
		c.ClientSessionCache = tls.NewLRUClientSessionCache(64)
	}
	return c, r.err
}

type distribution struct {
	hist    *hdr.PackedHistogram
	maximum int64
}

func (d *distribution) add(us int64) {
	if d.hist == nil {
		d.hist = hdr.NewPacked(1, math.MaxInt64/1000, 3)
	}
	if err := d.hist.RecordValue(us); err != nil {
		panic(err)
	} // time.Duration in microseconds is bounded by the histogram range.
	d.maximum = max(d.maximum, us)
}
func (d *distribution) summary(ps []float64) map[string]any {
	var n int64
	if d.hist != nil {
		n = d.hist.TotalCount()
	}
	vals := map[string]any{}
	for _, p := range ps {
		k := strconv.FormatFloat(p, 'f', -1, 64)
		vals[k] = nil
		if n > 0 && (p == 100 || p <= 100-100/float64(n)) {
			if p == 100 {
				vals[k] = d.maximum
			} else {
				vals[k] = d.hist.ValueAtPercentile(p)
			}
		}
	}
	result := map[string]any{"observations": n, "max_us": nil, "percentiles_us": vals}
	if n > 0 {
		result["max_us"] = d.maximum
	}
	return result
}

type handshakeStats struct {
	mu                                              sync.Mutex
	reported                                        bool
	active                                          sync.WaitGroup
	stop                                            context.Context
	cancel                                          context.CancelFunc
	start                                           time.Time
	ps                                              []float64
	requested                                       map[string]string
	negotiated                                      map[string]int
	endpoints                                       map[string]int
	seconds                                         map[int64]*distribution
	total                                           distribution
	full, resumed, tcpErrors, tlsErrors, mismatches int
}

func newHandshakeStats(p *properties.Properties) (*handshakeStats, error) {
	s := &handshakeStats{start: time.Now(), requested: map[string]string{}, negotiated: map[string]int{}, endpoints: map[string]int{}, seconds: map[int64]*distribution{}}
	for _, k := range []string{groupProp, minProp, maxProp, suiteProp, resumeProp} {
		if v, ok := p.Get(k); ok {
			s.requested[k] = v
		}
	}
	for _, v := range strings.Split(p.GetString(pctProp, "50,99,99.9"), ",") {
		n, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil || math.IsNaN(n) || n <= 0 || n > 100 {
			return nil, fmt.Errorf("invalid %s value %q", pctProp, v)
		}
		s.ps = append(s.ps, n)
	}
	s.stop, s.cancel = context.WithCancel(context.Background())
	return s, nil
}

func (s *handshakeStats) dialer(c *tls.Config, timeout time.Duration) func(context.Context, string, string) (net.Conn, error) {
	if timeout == 0 {
		timeout = 5 * time.Second
	}
	tcp := goredis.NewDialer(&goredis.Options{DialTimeout: timeout})
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		s.mu.Lock()
		if s.reported {
			s.mu.Unlock()
			return nil, net.ErrClosed
		}
		s.active.Add(1)
		s.mu.Unlock()
		defer s.active.Done()
		ctx, stopDial := context.WithCancel(ctx)
		defer stopDial()
		unhook := context.AfterFunc(s.stop, stopDial)
		defer unhook()
		if timeout > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, timeout)
			defer cancel()
		}
		raw, err := tcp(ctx, network, addr)
		if err != nil {
			s.mu.Lock()
			s.tcpErrors++
			s.mu.Unlock()
			return nil, err
		}
		config := c.Clone()
		if config.ServerName == "" {
			config.ServerName, _, err = net.SplitHostPort(addr)
			if err != nil {
				raw.Close()
				return nil, err
			}
		}
		conn := tls.Client(raw, config)
		begin := time.Now()
		err = conn.HandshakeContext(ctx)
		end := time.Now()
		if err != nil {
			raw.Close()
			s.mu.Lock()
			s.tlsErrors++
			s.mu.Unlock()
			return nil, fmt.Errorf("Redis TLS handshake: %w", err)
		}
		state := conn.ConnectionState()
		suite := tls.CipherSuiteName(state.CipherSuite)
		group := state.CurveID.String()
		if state.CurveID == 0 {
			group = "unavailable"
		}
		s.mu.Lock()
		s.negotiated[tls.VersionName(state.Version)+"/"+group+"/"+suite]++
		s.endpoints[addr]++
		if state.DidResume {
			s.resumed++
		} else {
			s.full++
		}
		us := end.Sub(begin).Microseconds()
		s.total.add(us)
		sec := int64(end.Sub(s.start) / time.Second)
		if s.seconds[sec] == nil {
			s.seconds[sec] = &distribution{}
		}
		s.seconds[sec].add(us)
		expected := s.requested[suiteProp]
		if expected != "" && suite != expected {
			s.mismatches++
		}
		s.mu.Unlock()
		if expected != "" && suite != expected {
			raw.Close()
			return nil, fmt.Errorf("Redis TLS negotiated %s, expected %s", suite, expected)
		}
		return conn, nil
	}
}
func (s *handshakeStats) report(w io.Writer) {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.reported {
		s.mu.Unlock()
		return
	}
	s.reported = true
	s.cancel()
	s.mu.Unlock()
	s.active.Wait()
	seconds := map[int64]any{}
	for i, d := range s.seconds {
		seconds[i] = d.summary(s.ps)
	}
	data := map[string]any{
		"go_version": runtime.Version(), "goarch": runtime.GOARCH, "provider": "Go crypto/tls",
		"requested": s.requested, "negotiated_protocol_group_suite": s.negotiated, "by_endpoint": s.endpoints,
		"full": s.full, "resumed": s.resumed, "tcp_errors": s.tcpErrors, "tls_errors": s.tlsErrors,
		"suite_mismatches": s.mismatches, "latency": s.total.summary(s.ps), "seconds": seconds,
	}
	b, _ := json.Marshal(data)
	fmt.Fprintf(w, "Redis TLS handshakes: %s\n", b)
}
