package index

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"testing"
)

// addToolCalls gives a session a message with one tool call part per entry
// of calls, which maps a tool call id to the tool's name.
func addToolCalls(t *testing.T, raw *sql.DB, sessionID string, calls map[string]string) {
	t.Helper()
	var parts []map[string]any
	for id, name := range calls {
		parts = append(parts, map[string]any{
			"type": "tool_call",
			"data": map[string]string{"id": id, "name": name, "input": "{}"},
		})
	}
	b, _ := json.Marshal(parts)
	if _, err := raw.Exec(`INSERT INTO messages VALUES (?, ?, 'assistant', ?, NULL, 1, NULL)`, sessionID+"-tools", sessionID, string(b)); err != nil {
		t.Fatal(err)
	}
}

// addChild adds a session that a tool call in the session parent started,
// with one message holding text.
func addChild(t *testing.T, raw *sql.DB, parent, id, text string) {
	t.Helper()
	if _, err := raw.Exec(`INSERT INTO sessions VALUES (?, ?, ?, 1, 0, 0, 0, 1, 5)`, id, parent, "title of "+id); err != nil {
		t.Fatal(err)
	}
	parts, _ := json.Marshal([]map[string]any{{"type": "text", "data": map[string]string{"text": text}}})
	if _, err := raw.Exec(`INSERT INTO messages VALUES (?, ?, 'user', ?, NULL, 1, NULL)`, id+"-a", id, string(parts)); err != nil {
		t.Fatal(err)
	}
}

func TestBuildStoresKind(t *testing.T) {
	src, raw := openTestCrushDB(t, testSource{id: "top", texts: []string{"alpha"}, updatedAt: 5})
	addToolCalls(t, raw, "top", map[string]string{"call_fetch": KindAgenticFetch, "call_task": "agent_dispatch"})
	addChild(t, raw, "top", "m1$$call_fetch", "fetch text")
	addChild(t, raw, "top", "m2$$call_task", "task text")
	// A tool call the parent no longer has, and a session without "$$" in its id.
	addChild(t, raw, "top", "m3$$call_missing", "missing text")
	addChild(t, raw, "top", "plain-child", "plain text")

	idx := openTestIndex(t)
	idx.SetEmbedder(fakeEmbedder())
	if n, err := idx.Build(context.Background(), src); err != nil || n != 5 {
		t.Fatalf("build indexed %d sessions, err %v; want 5, nil", n, err)
	}

	want := map[string]string{
		"top":              "",
		"m1$$call_fetch":   KindAgenticFetch,
		"m2$$call_task":    KindSubagent,
		"m3$$call_missing": KindSubagent,
		"plain-child":      KindSubagent,
	}
	listed, err := idx.ListSessions(false, 10)
	if err != nil || len(listed) != len(want) {
		t.Fatalf("list is %+v, %v; want %d sessions", listed, err, len(want))
	}
	for _, r := range listed {
		if r.Kind != want[r.SessionID] {
			t.Errorf("%s has kind %q, want %q", r.SessionID, r.Kind, want[r.SessionID])
		}
	}
	res, err := idx.Search("fetch", 10)
	if err != nil || len(res) != 1 || res[0].Kind != KindAgenticFetch {
		t.Errorf("search for fetch: %+v, %v; want one agentic fetch result", res, err)
	}
	res, err = idx.SearchBlended("task", 10)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, r := range res {
		if r.Kind != want[r.SessionID] {
			t.Errorf("blended search shows %s with kind %q, want %q", r.SessionID, r.Kind, want[r.SessionID])
		}
		found = found || r.SessionID == "m2$$call_task"
	}
	if !found {
		t.Errorf("blended search for task is %+v; want the subagent session among the results", res)
	}
}

func TestBuildFillsKindsOfOldIndex(t *testing.T) {
	// An index made before migration 4 stored the children without a kind, and
	// was fully encoded. Nothing of what it stored has to be made again.
	src, raw := openTestCrushDB(t, testSource{id: "top", texts: []string{"alpha"}, updatedAt: 5})
	addToolCalls(t, raw, "top", map[string]string{"call_fetch": KindAgenticFetch, "call_task": "agent_dispatch"})
	addChild(t, raw, "top", "m1$$call_fetch", "fetch text")
	addChild(t, raw, "top", "m2$$call_task", "task text")

	idx := openTestIndex(t)
	for _, s := range []struct{ id, parent string }{{"top", ""}, {"m1$$call_fetch", "top"}, {"m2$$call_task", "top"}} {
		if _, err := idx.conn.Exec(`INSERT INTO sessions (id,title,parent_session_id,created_at,updated_at) VALUES (?, ?, ?, 1, 5)`,
			s.id, "title of "+s.id, s.parent); err != nil {
			t.Fatal(err)
		}
	}
	// The index is up to date with the source and was built with an embedder.
	for _, kv := range [][2]string{{"last_indexed_at", "5"}, {"embedded", "1"}} {
		if _, err := idx.conn.Exec(`INSERT INTO meta VALUES (?, ?)`, kv[0], kv[1]); err != nil {
			t.Fatal(err)
		}
	}
	idx.SetEmbedder(fakeEmbedder())
	n, err := idx.Build(context.Background(), src)
	if err != nil || n != 0 {
		t.Fatalf("build indexed %d sessions, err %v; want 0, nil: only the kinds are written", n, err)
	}

	want := map[string]string{"top": "", "m1$$call_fetch": KindAgenticFetch, "m2$$call_task": KindSubagent}
	for id, kind := range want {
		var got string
		if err := idx.conn.QueryRow(`SELECT kind FROM sessions WHERE id = ?`, id).Scan(&got); err != nil || got != kind {
			t.Errorf("kind of %s is %q, err %v; want %q", id, got, err, kind)
		}
	}
	// The stored work is kept: no chunks were made and the flag that the index
	// was encoded still stands.
	if chunks := countRows(t, idx, "chunks"); chunks != 0 {
		t.Errorf("the build made %d chunks, want none", chunks)
	}
	if !idx.embeddedFlagSet() {
		t.Error("the embedded flag is gone after the build")
	}
	if last, err := idx.LastIndexedAt(); err != nil || last != 5 {
		t.Errorf("last_indexed_at is %d, err %v; want 5", last, err)
	}
	// Every kind is known now, so the next build has nothing to look up.
	if n, err := idx.Build(context.Background(), src); err != nil || n != 0 {
		t.Errorf("second build indexed %d sessions, err %v; want 0, nil", n, err)
	}
}

func TestKindFilter(t *testing.T) {
	src, raw := openTestCrushDB(t, testSource{id: "top", texts: []string{"alpha"}, updatedAt: 5})
	addToolCalls(t, raw, "top", map[string]string{"call_fetch": KindAgenticFetch, "call_task": "agent_dispatch"})
	addChild(t, raw, "top", "m1$$call_fetch", "fetch text")
	addChild(t, raw, "top", "m2$$call_task", "task text")

	idx := openTestIndex(t)
	idx.SetEmbedder(fakeEmbedder())
	if n, err := idx.Build(context.Background(), src); err != nil || n != 3 {
		t.Fatalf("build indexed %d sessions, err %v; want 3, nil", n, err)
	}

	for _, tc := range []struct {
		name      string
		filter    KindFilter
		stats     int64
		list      []string
		keywords  map[string]string // query -> the only session it may find, or "" for none
		near      string            // the session whose chunk is nearest to "fetch" and must come first, or "" when no chunk may pass
		terms     string            // a word whose terms must find no chunk
		termsFind map[string]string // a word -> the session whose chunk its terms must find
	}{
		{
			name:      "all",
			filter:    KindAll,
			stats:     3,
			list:      []string{"m1$$call_fetch", "m2$$call_task", "top"},
			keywords:  map[string]string{"alpha": "top", "fetch": "m1$$call_fetch", "task": "m2$$call_task"},
			near:      "m1$$call_fetch",
			termsFind: map[string]string{"alpha": "top"},
		},
		{
			name:     "top level",
			filter:   KindTopLevel,
			stats:    1,
			list:     []string{"top"},
			keywords: map[string]string{"alpha": "top", "fetch": "", "task": ""},
			near:     "top",
			terms:    "fetch",
		},
		{
			name:     "subagents",
			filter:   KindSubagents,
			stats:    2,
			list:     []string{"m1$$call_fetch", "m2$$call_task"},
			keywords: map[string]string{"alpha": "", "fetch": "m1$$call_fetch", "task": "m2$$call_task"},
			near:     "m1$$call_fetch",
			terms:    "alpha",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			idx.SetKindFilter(tc.filter)
			if n, err := idx.Stats(); err != nil || n != tc.stats {
				t.Errorf("stats: %d, %v; want %d, nil", n, err, tc.stats)
			}
			listed, err := idx.ListSessions(false, 10)
			if err != nil {
				t.Fatal(err)
			}
			var ids []string
			for _, r := range listed {
				ids = append(ids, r.SessionID)
			}
			slices.Sort(ids)
			if !slices.Equal(ids, tc.list) {
				t.Errorf("list is %v, want %v", ids, tc.list)
			}
			for q, wantID := range tc.keywords {
				// The keyword search finds one session at most, and it is wantID unless
				// that is "". The fake embedder ranks every allowed session, so a
				// blended search may return more, but only sessions of the list.
				has := func(res []Result) bool {
					for _, r := range res {
						if r.SessionID == wantID {
							return true
						}
					}
					return false
				}
				if res, err := idx.Search(q, 10); err != nil || len(res) > 1 || (len(res) == 0) != (wantID == "") || (len(res) == 1 && res[0].SessionID != wantID) {
					t.Errorf("search for %s: %+v, %v; want %s", q, res, err, wantID)
				}
				blended, err := idx.SearchBlended(q, 10)
				if err != nil {
					t.Fatal(err)
				}
				for _, r := range blended {
					if !slices.Contains(tc.list, r.SessionID) {
						t.Errorf("blended search for %s shows %s, which the filter leaves out", q, r.SessionID)
					}
				}
				if has(blended) != (wantID != "") {
					t.Errorf("blended search for %s: %+v, %v; want %s among the results or not, like the keyword search", q, blended, err, wantID)
				}
			}
			// The numbering list keeps every session, whatever the filter.
			if numbered, err := idx.ListSessions(true, 10); err != nil || len(numbered) != 3 {
				t.Errorf("numbering list has %d sessions, %v; want 3", len(numbered), err)
			}
			// The chunk queries leave the kinds out too. The fake embedder ranks every
			// allowed chunk, so the best one comes first when any may pass.
			hits, err := idx.NearestChunks(fakeVector("fetch"), 5)
			if err != nil {
				t.Fatal(err)
			}
			for _, h := range hits {
				if !slices.Contains(tc.list, h.SessionID) {
					t.Errorf("a nearest chunk belongs to %s, which the filter leaves out", h.SessionID)
				}
			}
			if len(hits) == 0 || hits[0].SessionID != tc.near {
				t.Errorf("the nearest chunk belongs to %v, want %s", hits, tc.near)
			}
			if tc.terms != "" {
				if hits, err := idx.ChunksByTerms(fakeTerms(tc.terms), 5); err != nil || len(hits) != 0 {
					t.Errorf("terms of %s found %+v, %v; want nothing", tc.terms, hits, err)
				}
			}
			for word, wantID := range tc.termsFind {
				hits, err := idx.ChunksByTerms(fakeTerms(word), 5)
				if err != nil || len(hits) != 1 || hits[0].SessionID != wantID {
					t.Errorf("terms of %s found %+v, %v; want a chunk of %s", word, hits, err, wantID)
				}
			}
		})
	}
}
