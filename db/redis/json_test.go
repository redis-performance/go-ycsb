// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// See the License for the specific language governing permissions and
// limitations under the License.

package redis

import (
	"context"
	"strings"
	"testing"
)

func jsonCommands(nodes *fakeNodes) []string {
	var out []string
	for _, c := range nodes.take() {
		out = append(out, strings.Join(c.args, " "))
	}
	return out
}

// redis.jsonmode: only the json datatype has modes, "field" is the default.
func TestParseJSONMode(t *testing.T) {
	for _, c := range []struct {
		datatype, mode string
		doc, fails     bool
	}{
		{JSON_DATATYPE, "", false, true}, // the property's default is applied by the caller
		{JSON_DATATYPE, JSON_MODE_FIELD, false, false},
		{JSON_DATATYPE, JSON_MODE_DOCUMENT, true, false},
		{HASH_DATATYPE, JSON_MODE_FIELD, false, false},
		{HASH_DATATYPE, JSON_MODE_DOCUMENT, false, true},
		{STRING_DATATYPE, JSON_MODE_DOCUMENT, false, true},
		{JSON_DATATYPE, "documents", false, true},
	} {
		doc, err := parseJSONMode(c.datatype, c.mode)
		if (err != nil) != c.fails || doc != c.doc {
			t.Errorf("parseJSONMode(%q, %q) = %v, %v; want %v, fails %v", c.datatype, c.mode, doc, err, c.doc, c.fails)
		}
	}
	if redisJSONModeDefault != JSON_MODE_FIELD {
		t.Errorf("default json mode = %q, want %q (hash and field-mode runs must not change)", redisJSONModeDefault, JSON_MODE_FIELD)
	}
}

// A record is one JSON object of the very string values a hash holds, written
// by one JSON.SET key $ <object> (insert, batch insert and a full update) and
// read by one JSON.GET key.
func TestJSONDocumentMode(t *testing.T) {
	ctx := context.Background()
	for _, mode := range []string{"single", "cluster"} {
		t.Run(mode, func(t *testing.T) {
			r, nodes := newFakeRedis(t, mode, JSON_DATATYPE)
			r.jsonDoc = true
			keys, values := testRecords(3)
			want := `{"field0":"a0","field1":"b0","field2":"c0"}`

			if err := r.Insert(ctx, "usertable", keys[0], values[0]); err != nil {
				t.Fatalf("Insert: %v", err)
			}
			if got := jsonCommands(nodes); len(got) != 1 || got[0] != "JSON.SET usertable/user0 $ "+want {
				t.Fatalf("Insert sent %q, want one JSON.SET with the string values (no base64)", got)
			}

			if err := r.BatchInsert(ctx, "usertable", keys, values); err != nil {
				t.Fatalf("BatchInsert: %v", err)
			}
			if got := jsonCommands(nodes); len(got) != 3 || got[0] != "JSON.SET usertable/user0 $ "+want {
				t.Fatalf("BatchInsert sent %q, want one JSON.SET per record, the command Insert sends", got)
			}

			if err := r.Update(ctx, "usertable", keys[0], values[0]); err != nil {
				t.Fatalf("Update: %v", err)
			}
			if got := jsonCommands(nodes); len(got) != 1 || got[0] != "JSON.SET usertable/user0 $ "+want {
				t.Fatalf("a full Update sent %q, want one JSON.SET replacing the document", got)
			}

			data, err := r.Read(ctx, "usertable", keys[0], []string{"field0", "field1", "field2"})
			if err != nil {
				t.Fatalf("Read: %v", err)
			}
			if got := jsonCommands(nodes); len(got) != 1 || got[0] != "JSON.GET usertable/user0" {
				t.Fatalf("a whole-record Read sent %q, want one JSON.GET key", got)
			}
			if len(data) != 3 || string(data["field0"]) != "a" || string(data["field2"]) != "c" {
				t.Fatalf("Read returned %v", data)
			}
			if _, err := r.Read(ctx, "usertable", keys[0], nil); err != nil {
				t.Fatalf("Read with no field list: %v", err)
			}
			if got := jsonCommands(nodes); len(got) != 1 || got[0] != "JSON.GET usertable/user0" {
				t.Fatalf("Read with no field list sent %q, want one JSON.GET key", got)
			}
		})
	}
}

// Not every field: the per-field commands, as in field mode (a partial update
// must not replace the document, a partial read must not return all of it).
func TestJSONDocumentModePartial(t *testing.T) {
	r, _ := newFakeRedis(t, "single", JSON_DATATYPE)
	r.jsonDoc = true // fieldcount is 3
	for _, c := range []struct {
		fields       []string
		values       map[string][]byte
		read, update bool
	}{
		{nil, nil, true, false},
		{[]string{"a", "b", "c"}, map[string][]byte{"a": nil, "b": nil, "c": nil}, true, true},
		{[]string{"a"}, map[string][]byte{"a": nil}, false, false},
		{[]string{"a", "b"}, map[string][]byte{"a": nil, "b": nil}, false, false},
	} {
		if got := r.wholeDocumentRead(c.fields); got != c.read {
			t.Errorf("wholeDocumentRead(%v) = %v, want %v", c.fields, got, c.read)
		}
		if got := r.wholeDocumentUpdate(c.values); got != c.update {
			t.Errorf("wholeDocumentUpdate(%v fields) = %v, want %v", len(c.values), got, c.update)
		}
	}
	r.jsonDoc = false
	if r.wholeDocumentRead(nil) || r.wholeDocumentUpdate(map[string][]byte{"a": nil, "b": nil, "c": nil}) {
		t.Error("field mode must never take the whole-document commands")
	}
}

// A missing key is an error, as HGETALL's empty reply is for a hash; so is an
// empty or foreign document.
func TestJSONDocumentModeMissingKey(t *testing.T) {
	ctx := context.Background()
	for _, doc := range []string{"nil", "{}", `[{"field0":"a"}]`, `{"field0":1}`} {
		r, nodes := newFakeRedis(t, "single", JSON_DATATYPE)
		r.jsonDoc = true
		nodes.mu.Lock()
		nodes.jsonDoc = doc
		nodes.mu.Unlock()
		if _, err := r.Read(ctx, "usertable", "user0", nil); err == nil {
			t.Errorf("Read of the reply %s succeeded, want an error", doc)
		}
	}
}

// Field mode (the default) is what it was: path "." and the base64 of the values.
func TestJSONFieldModeUnchanged(t *testing.T) {
	ctx := context.Background()
	r, nodes := newFakeRedis(t, "single", JSON_DATATYPE)
	if r.jsonDoc {
		t.Fatal("json document mode is on by default")
	}
	if err := r.Insert(ctx, "usertable", "user0", map[string][]byte{"field0": []byte("a")}); err != nil {
		t.Fatalf("Insert: %v", err)
	}
	if got := jsonCommands(nodes); len(got) != 1 || got[0] != `JSON.SET usertable/user0 . {"field0":"YQ=="}` {
		t.Fatalf("field-mode Insert sent %q", got)
	}
}
