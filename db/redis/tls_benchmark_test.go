package redis

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/magiconair/properties"
	goredis "github.com/redis/go-redis/v9"
)

func TestRedisTLSBenchmarkProperties(t *testing.T) {
	for _, tc := range []struct{ k, v string }{{groupProp, ""}, {groupProp, "X25519,X25519MLKEM768"}, {groupProp, "unknown"}, {maxProp, "1.7"}, {suiteProp, "X25519"}, {resumeProp, "perhaps"}} {
		p := properties.NewProperties()
		p.Set(tc.k, tc.v)
		if _, err := parseTLS(p); err == nil {
			t.Errorf("%s=%q accepted", tc.k, tc.v)
		}
	}
	for _, pair := range [][4]string{{minProp, "TLSv1.3", maxProp, "TLSv1.2"}, {groupProp, "X25519", minProp, "TLSv1.2"}, {groupProp, "X25519", redisTLSInsecureSkipVerify, "true"}} {
		p := properties.NewProperties()
		p.Set(pair[0], pair[1])
		p.Set(pair[2], pair[3])
		if _, err := parseTLS(p); err == nil {
			t.Fatal(pair)
		}
	}
	for _, v := range []string{"", "NaN", "-2", "101", "99,,100"} {
		p := properties.NewProperties()
		p.Set(pctProp, v)
		if _, err := newHandshakeStats(p); err == nil {
			t.Error(v)
		}
	}
}

func TestRedisTLSLatencyReport(t *testing.T) {
	var d distribution
	for i := 1; i <= 10000; i++ {
		d.add(int64(i))
		if i == 999 || i == 1000 || i == 9999 || i == 10000 {
			row := d.summary([]float64{99.9, 99.99, 100})
			ps := row["percentiles_us"].(map[string]any)
			if (ps["99.9"] != nil) != (i >= 1000) || (ps["99.99"] != nil) != (i >= 10000) || row["max_us"] != int64(i) || ps["100"] != int64(i) {
				t.Fatal(i, row)
			}
		}
	}
}

func TestRedisTLSHandshakeAccounting(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
	server.TLS = &tls.Config{CurvePreferences: []tls.CurveID{tls.X25519}, MinVersion: tls.VersionTLS13}
	server.StartTLS()
	defer server.Close()
	p := properties.NewProperties()
	p.Set(groupProp, "X25519")
	p.Set(resumeProp, "true")
	cfg, err := parseTLS(p)
	if err != nil {
		t.Fatal(err)
	}
	cfg.RootCAs = x509.NewCertPool()
	cfg.RootCAs.AddCert(server.Certificate())
	stats, err := newHandshakeStats(p)
	if err != nil {
		t.Fatal(err)
	}
	dial := stats.dialer(cfg, time.Second)
	for i := 0; i < 2; i++ {
		if i == 1 {
			stats.start = stats.start.Add(-2 * time.Second)
		}
		c, err := dial(context.Background(), "tcp", server.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprint(c, "GET / HTTP/1.0\r\nHost: localhost\r\n\r\n")
		var b [128]byte
		if _, err := c.Read(b[:]); err != nil {
			t.Fatal(err)
		}
		c.Close()
	}
	if stats.full != 1 || stats.resumed != 1 {
		t.Fatalf("full=%d resumed=%d", stats.full, stats.resumed)
	}
	untrusted := cfg.Clone()
	untrusted.ClientSessionCache = nil
	untrusted.RootCAs = x509.NewCertPool()
	if _, err := stats.dialer(untrusted, time.Second)(context.Background(), "tcp", server.Listener.Addr().String()); err == nil {
		t.Fatal("untrusted CA accepted")
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	if _, err = dial(context.Background(), "tcp", addr); err == nil {
		t.Fatal("closed port accepted")
	}
	var buf bytes.Buffer
	stats.report(&buf)
	stats.report(&buf)
	var result struct {
		Full, Resumed int
		TCP           int `json:"tcp_errors"`
		TLS           int `json:"tls_errors"`
		Seconds       map[string]struct{ Observations int }
	}
	if err := json.Unmarshal([]byte(strings.TrimPrefix(buf.String(), "Redis TLS handshakes: ")), &result); err != nil {
		t.Fatal(err)
	}
	var count int
	for _, d := range result.Seconds {
		count += d.Observations
	}
	if result.TCP != 1 || result.TLS != 1 || result.Full != 1 || result.Resumed != 1 || count != 2 || len(result.Seconds) != 2 {
		t.Fatal(result)
	}
}

// test/integration/redis_tls_groups.py creates disposable single-group endpoints.
func TestRedisTLSRealServer(t *testing.T) {
	ca := os.Getenv("YCSB_TLS_TEST_CA")
	if ca == "" {
		t.Skip("run test/integration/redis_tls_groups.py")
	}
	group := os.Getenv("YCSB_TLS_TEST_GROUP")
	other := "X25519"
	if group == other {
		other = "X25519MLKEM768"
	}
	for _, mode := range []string{"single", "cluster"} {
		t.Run(mode, func(t *testing.T) {
			p := properties.NewProperties()
			addr := os.Getenv("YCSB_TLS_TEST_" + strings.ToUpper(mode))
			for k, v := range map[string]string{redisMode: mode, redisAddr: addr, redisTLSCA: ca, groupProp: group, suiteProp: "TLS_AES_128_GCM_SHA256", "threadcount": "1", redisPoolSize: "1", redisMinIdleConns: "0", redisDialerRetries: "1", redisMaxRetries: "-1", redisMaxRedirects: "-1"} {
				p.Set(k, v)
			}
			client, err := (redisCreator{}).Create(p)
			if err != nil {
				t.Fatal(err)
			}
			r := client.(*redis)
			defer r.Close()
			ctx := context.Background()
			tasks := func() {
				for i := 0; i < 32; i++ {
					if err := r.Insert(ctx, "tls-test", fmt.Sprint(i), map[string][]byte{"f": []byte("value")}); err != nil {
						t.Fatal(err)
					}
				}
			}
			tasks()
			stats := r.tlsStats
			n := 1
			if mode == "cluster" {
				n = 3
			}
			stats.mu.Lock()
			initial := stats.full
			nodes := len(stats.endpoints)
			expected := stats.negotiated["TLS 1.3/"+group+"/TLS_AES_128_GCM_SHA256"]
			stats.mu.Unlock()
			if nodes != n || initial < n || initial != expected {
				t.Fatalf("endpoints=%d full=%d expected group/suite=%d", nodes, initial, expected)
			}
			// Kill an observed benchmark connection from a separate verified control client.
			var target string
			stats.mu.Lock()
			for s := range stats.endpoints {
				target = s
				break
			}
			stats.mu.Unlock()
			cfg, err := parseTLS(p)
			if err != nil {
				t.Fatal(err)
			}
			ctl := goredis.NewClient(&goredis.Options{Addr: target, TLSConfig: cfg})
			defer ctl.Close()
			killed, err := ctl.Do(ctx, "CLIENT", "KILL", "TYPE", "normal", "SKIPME", "yes").Int()
			if err != nil || killed < 1 {
				t.Fatalf("CLIENT KILL: %d %v", killed, err)
			}
			// The first command can observe EOF. The following workload must use the replacement.
			for i := 0; i < 32; i++ {
				_ = r.client.Del(ctx, fmt.Sprintf("probe/%d", i)).Err()
			}
			tasks()
			stats.mu.Lock()
			after := stats.full
			stats.mu.Unlock()
			if after <= initial {
				t.Fatalf("disconnect: before=%d after=%d", initial, after)
			}
			p.Set(redisTLSCA, os.Getenv("YCSB_TLS_TEST_WRONG_CA"))
			if db, err := (redisCreator{}).Create(p); err == nil {
				db.Close()
				t.Fatal("untrusted CA accepted")
			} else if !strings.Contains(err.Error(), "unknown authority") {
				t.Fatalf("expected a certificate trust failure, got %v", err)
			}
			p.Set(redisTLSCA, ca)
			p.Set(groupProp, other)
			if db, err := (redisCreator{}).Create(p); err == nil {
				db.Close()
				t.Fatal("mismatched group accepted")
			} else if !strings.Contains(err.Error(), "TLS handshake") {
				t.Fatalf("group mismatch failed at wrong stage: %v", err)
			}
			p.Set(groupProp, group)
			p.Set(suiteProp, "TLS_AES_256_GCM_SHA384")
			if db, err := (redisCreator{}).Create(p); err == nil {
				db.Close()
				t.Fatal("mismatched suite accepted")
			} else if !strings.Contains(err.Error(), "expected TLS_AES_256_GCM_SHA384") {
				t.Fatalf("suite mismatch failed at wrong stage: %v", err)
			}
			if mode == "single" {
				// A Redis AUTH error follows a successful TLS negotiation.
				p.Set(suiteProp, "TLS_AES_128_GCM_SHA256")
				p.Set(redisUsername, "nonexistent-ycsb-test-user")
				p.Set(redisPassword, "invalid-test-credential")
				opt, err := getOptionsSingle(p)
				if err != nil {
					t.Fatal(err)
				}
				observed, err := newHandshakeStats(p)
				if err != nil {
					t.Fatal(err)
				}
				opt.Dialer = observed.dialer(opt.TLSConfig, opt.DialTimeout)
				bad := goredis.NewClient(opt)
				err = bad.Ping(ctx).Err()
				bad.Close()
				if err == nil || !strings.Contains(err.Error(), "WRONGPASS") || observed.full != 1 || observed.tlsErrors != 0 {
					t.Fatalf("AUTH: %v; full=%d tlsErrors=%d", err, observed.full, observed.tlsErrors)
				}
			}
		})
	}
}

func TestRedisTLSOrdinaryTLS12(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.NotFoundHandler())
	srv.TLS = &tls.Config{MaxVersion: tls.VersionTLS12}
	srv.StartTLS()
	defer srv.Close()
	path := t.TempDir() + "/ca.pem"
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	p := properties.NewProperties()
	p.Set(redisTLSCA, path)
	c, err := parseTLS(p)
	if err != nil {
		t.Fatal(err)
	}
	stats, err := newHandshakeStats(p)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := stats.dialer(c, time.Second)(context.Background(), "tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if conn.(*tls.Conn).ConnectionState().Version != tls.VersionTLS12 || stats.full != 1 {
		t.Fatal("ordinary TLS 1.2 handshake missing")
	}
	if plain, err := parseTLS(properties.NewProperties()); plain != nil || err != nil {
		t.Fatal("plaintext default changed")
	}
}

func TestRedisTLSShutdownWithPendingHandshake(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	stats, err := newHandshakeStats(properties.NewProperties())
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := stats.dialer(&tls.Config{}, time.Minute)(context.Background(), "tcp", listener.Addr().String())
		done <- err
	}()
	peer, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	peer.SetReadDeadline(time.Now().Add(time.Second))
	var b [1]byte
	if _, err := peer.Read(b[:]); err != nil {
		t.Fatal(err)
	} // a ClientHello was sent
	stats.report(io.Discard)
	if err := <-done; err == nil || stats.tlsErrors != 1 {
		t.Fatalf("pending dial: %v, failures=%d", err, stats.tlsErrors)
	}
}
