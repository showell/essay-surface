package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// testKey is the director key the tests write to their own temporary key
// file; it is no real key.
const testKey = "test-director-key-0123456789"

// testFeedback is a feedback endpoint whose key file holds testKey, in
// front of the accounts, so a post from far away with no log-in reaches it.
// Gives the handler, the key file and the records file.
func testFeedback(t *testing.T) (http.Handler, string, string) {
	t.Helper()
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "director_key")
	if err := os.WriteFile(keyFile, []byte(testKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	records := filepath.Join(dir, "feedback", "animation_feedback.jsonl")
	_, behindLogin, _ := testAccounts(t)
	f := &feedback{keyFile: keyFile, records: records}
	return f.wrap(behindLogin), keyFile, records
}

// postFeedback sends a post from a public address, with key as the header
// unless it is "", which sends none.
func postFeedback(h http.Handler, method, key, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, feedbackPath, strings.NewReader(body))
	req.RemoteAddr = "203.0.113.7:51000"
	req.Header.Set("User-Agent", "TestBrowser/1.0")
	req.Header.Set("Content-Type", "text/plain")
	if key != "" {
		req.Header.Set(directorKeyHeader, key)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func readFeedback(t *testing.T, path string) []FeedbackRecord {
	t.Helper()
	src, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []FeedbackRecord
	sc := bufio.NewScanner(bytes.NewReader(src))
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for sc.Scan() {
		dec := json.NewDecoder(bytes.NewReader(sc.Bytes()))
		dec.DisallowUnknownFields()
		var r FeedbackRecord
		if err := dec.Decode(&r); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		out = append(out, r)
	}
	return out
}

func TestFeedbackKeyRightIsRecordedWithoutLogin(t *testing.T) {
	h, _, records := testFeedback(t)
	rec := postFeedback(h, "POST", testKey, "scene 2: the dog is late")
	if rec.Code != http.StatusNoContent || rec.Body.Len() != 0 {
		t.Fatalf("got %d: %q", rec.Code, rec.Body.String())
	}
	got := readFeedback(t, records)
	if len(got) != 1 || got[0].Body != "scene 2: the dog is late" || got[0].UserAgent != "TestBrowser/1.0" || got[0].Time == "" {
		t.Fatalf("records: %+v", got)
	}
	// A second post is a second line, after the first.
	postFeedback(h, "POST", testKey, "second")
	if got = readFeedback(t, records); len(got) != 2 || got[1].Body != "second" {
		t.Fatalf("records: %+v", got)
	}
}

func TestFeedbackKeyWrongOrMissingIsRefused(t *testing.T) {
	h, _, records := testFeedback(t)
	for name, key := range map[string]string{
		"missing":        "",
		"wrong":          "not-the-director-key-at-all",
		"a prefix":       testKey[:len(testKey)-1],
		"with more":      testKey + "x",
		"another's case": strings.ToUpper(testKey),
	} {
		rec := postFeedback(h, "POST", key, "should not be kept")
		if rec.Code != http.StatusForbidden {
			t.Errorf("key %s: got %d", name, rec.Code)
		}
	}
	if got := readFeedback(t, records); len(got) != 0 {
		t.Fatalf("refused posts were recorded: %+v", got)
	}
}

func TestFeedbackKeyFileMissingOrUnfitRefusesEveryPost(t *testing.T) {
	h, keyFile, records := testFeedback(t)
	unfit := map[string]func(){
		"missing":       func() { os.Remove(keyFile) },
		"empty":         func() { os.WriteFile(keyFile, []byte("\n"), 0o600) },
		"blank":         func() { os.WriteFile(keyFile, []byte("  \t\n"), 0o600) },
		"open to group": func() { os.WriteFile(keyFile, []byte(testKey), 0o600); os.Chmod(keyFile, 0o640) },
	}
	for name, spoil := range unfit {
		os.Remove(keyFile)
		spoil()
		// The right key, and a blank one like the file's, are both refused.
		for _, key := range []string{testKey, " "} {
			if rec := postFeedback(h, "POST", key, "kept?"); rec.Code != http.StatusForbidden {
				t.Errorf("key file %s, key %q: got %d", name, key, rec.Code)
			}
		}
	}
	if got := readFeedback(t, records); len(got) != 0 {
		t.Fatalf("posts were recorded without a fit key file: %+v", got)
	}
	// Written back, the same handler takes the key again: the file is read
	// on each post.
	os.Remove(keyFile)
	os.WriteFile(keyFile, []byte(testKey), 0o600)
	if rec := postFeedback(h, "POST", testKey, "back"); rec.Code != http.StatusNoContent {
		t.Fatalf("with the key file back: got %d", rec.Code)
	}
	// A short key is the owner's choice, and is taken.
	os.WriteFile(keyFile, []byte("elf\n"), 0o600)
	if rec := postFeedback(h, "POST", "elf", "short"); rec.Code != http.StatusNoContent {
		t.Fatalf("a short key: got %d", rec.Code)
	}
	if rec := postFeedback(h, "POST", "el", "short"); rec.Code != http.StatusForbidden {
		t.Fatalf("a short key's prefix: got %d", rec.Code)
	}
}

func TestFeedbackOversizeIsRefused(t *testing.T) {
	h, _, records := testFeedback(t)
	if rec := postFeedback(h, "POST", testKey, strings.Repeat("a", maxFeedback+1)); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("one byte over: got %d", rec.Code)
	}
	// A body whose length the request doesn't say is cut at the cap too.
	req := httptest.NewRequest("POST", feedbackPath, strings.NewReader(strings.Repeat("b", maxFeedback+1)))
	req.ContentLength = -1
	req.Header.Set(directorKeyHeader, testKey)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("unsaid length, one byte over: got %d", rec.Code)
	}
	if got := readFeedback(t, records); len(got) != 0 {
		t.Fatalf("an oversize post was recorded: %d records", len(got))
	}
	if rec := postFeedback(h, "POST", testKey, strings.Repeat("c", maxFeedback)); rec.Code != http.StatusNoContent {
		t.Fatalf("exactly the cap: got %d", rec.Code)
	}
	if got := readFeedback(t, records); len(got) != 1 || len(got[0].Body) != maxFeedback {
		t.Fatalf("the post at the cap was not kept whole")
	}
}

func TestFeedbackBodyStoredVerbatim(t *testing.T) {
	h, _, records := testFeedback(t)
	bodies := []string{
		`{"scene":3,"t":12.5,"note":"the cat\nframes the dog","x":"<b>&amp;</b>"}`,
		"not json at all, with \"quotes\", \\ and a tab\there\r\n",
		"",
		"ünïcödé ✓ 🎄",
	}
	for _, b := range bodies {
		if rec := postFeedback(h, "POST", testKey, b); rec.Code != http.StatusNoContent {
			t.Fatalf("%q: got %d", b, rec.Code)
		}
	}
	got := readFeedback(t, records)
	if len(got) != len(bodies) {
		t.Fatalf("%d records, %d posts", len(got), len(bodies))
	}
	for i, b := range bodies {
		if got[i].Body != b {
			t.Errorf("post %d: kept %q, sent %q", i, got[i].Body, b)
		}
	}
	// One line a post: a body's newlines are escaped inside its line.
	src, _ := os.ReadFile(records)
	if n := bytes.Count(src, []byte("\n")); n != len(bodies) {
		t.Fatalf("%d lines for %d posts", n, len(bodies))
	}
}

func TestFeedbackOnlyPostAndOnlyItsPath(t *testing.T) {
	h, _, records := testFeedback(t)
	for _, m := range []string{"GET", "PUT", "OPTIONS", "DELETE"} {
		rec := postFeedback(h, m, testKey, "x")
		if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "POST" {
			t.Errorf("%s: got %d, Allow %q", m, rec.Code, rec.Header().Get("Allow"))
		}
	}
	if got := readFeedback(t, records); len(got) != 0 {
		t.Fatalf("a method other than POST was recorded")
	}
	// Any other path still goes through the log-in, key or not.
	for _, path := range []string{"/animation_feedback/", "/animation_feedbackx", "/notes/a.note/comments"} {
		req := httptest.NewRequest("POST", path, strings.NewReader("x"))
		req.RemoteAddr = "203.0.113.7:51000"
		req.Header.Set(directorKeyHeader, testKey)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: got %d, not the log-in's 401", path, rec.Code)
		}
	}
}
