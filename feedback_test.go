package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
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

// getFeedback asks for the records as postFeedback posts, and decodes the
// answer strictly when it is a 200. Gives the answer and the records.
func getFeedback(t *testing.T, h http.Handler, key string) (*httptest.ResponseRecorder, []map[string]string) {
	t.Helper()
	rec := postFeedback(h, "GET", key, "")
	if rec.Code != http.StatusOK {
		return rec, nil
	}
	var got []map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("not a JSON array of strings: %v: %q", err, rec.Body.String())
	}
	if got == nil {
		t.Fatalf("no records must be [], got %q", rec.Body.String())
	}
	for _, r := range got {
		if len(r) != 2 || r["time"] == "" {
			t.Fatalf("a record is {time, body} alone: %v", r)
		}
		if _, ok := r["body"]; !ok {
			t.Fatalf("a record without its body: %v", r)
		}
	}
	return rec, got
}

func TestFeedbackGetGivesTheRecordsVerbatim(t *testing.T) {
	h, _, _ := testFeedback(t)
	// No file yet: an empty array.
	rec, got := getFeedback(t, h, testKey)
	if rec.Code != http.StatusOK || len(got) != 0 || rec.Header().Get(leftOutHeader) != "0" {
		t.Fatalf("no records: got %d %q, left out %q", rec.Code, rec.Body.String(), rec.Header().Get(leftOutHeader))
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("headers: %q, %q", ct, rec.Header().Get("Cache-Control"))
	}
	bodies := []string{
		`{"card":"xmas","movie_time":12.5,"text":"the cat\nframes <b>the</b> dog & tree"}`,
		"not json, \"quoted\"",
		"",
	}
	for _, b := range bodies {
		postFeedback(h, "POST", testKey, b)
	}
	rec, got = getFeedback(t, h, testKey)
	if len(got) != len(bodies) {
		t.Fatalf("%d records for %d posts", len(got), len(bodies))
	}
	for i, b := range bodies {
		if got[i]["body"] != b {
			t.Errorf("record %d: %q, sent %q", i, got[i]["body"], b)
		}
	}
	// The user agent stays in the file, never in the answer, and < > & go
	// out as they came.
	if strings.Contains(rec.Body.String(), "TestBrowser") || !strings.Contains(rec.Body.String(), "<b>the</b> dog & tree") {
		t.Fatalf("answer: %s", rec.Body.String())
	}
}

func TestFeedbackGetKeyWrongOrMissingIsRefused(t *testing.T) {
	h, keyFile, _ := testFeedback(t)
	postFeedback(h, "POST", testKey, "a secret note")
	for _, key := range []string{"", "wrong", testKey[1:]} {
		rec := postFeedback(h, "GET", key, "")
		if rec.Code != http.StatusForbidden || strings.Contains(rec.Body.String(), "secret") {
			t.Errorf("key %q: got %d %q", key, rec.Code, rec.Body.String())
		}
	}
	os.Chmod(keyFile, 0o644)
	if rec := postFeedback(h, "GET", testKey, ""); rec.Code != http.StatusForbidden {
		t.Fatalf("a key file open to others: got %d", rec.Code)
	}
}

func TestFeedbackGetIsCappedToTheNewest(t *testing.T) {
	h, _, records := testFeedback(t)
	// More records than the cap, written straight to the file.
	f := &feedback{records: records}
	extra := 7
	for i := 0; i < maxFeedbackRecords+extra; i++ {
		if err := f.append(FeedbackRecord{Time: "t", Body: fmt.Sprint(i)}); err != nil {
			t.Fatal(err)
		}
	}
	rec, got := getFeedback(t, h, testKey)
	if len(got) != maxFeedbackRecords || got[0]["body"] != fmt.Sprint(extra) || got[len(got)-1]["body"] != fmt.Sprint(maxFeedbackRecords+extra-1) {
		t.Fatalf("%d records, first %q", len(got), got[0]["body"])
	}
	if rec.Header().Get(leftOutHeader) != fmt.Sprint(extra) {
		t.Fatalf("left out: %q", rec.Header().Get(leftOutHeader))
	}

	// The bytes cap: big bodies past it leave the older out, but the newest
	// always goes.
	os.Remove(records)
	big := strings.Repeat("x", maxFeedback)
	n := maxFeedbackBytes/maxFeedback + 3
	for i := 0; i < n; i++ {
		f.append(FeedbackRecord{Time: "t", Body: big})
	}
	rec, got = getFeedback(t, h, testKey)
	if len(got) != maxFeedbackBytes/maxFeedback || rec.Header().Get(leftOutHeader) != "3" {
		t.Fatalf("bytes cap: %d records, left out %q", len(got), rec.Header().Get(leftOutHeader))
	}
}

func TestFeedbackGetOfABrokenFileIsA500(t *testing.T) {
	h, _, records := testFeedback(t)
	postFeedback(h, "POST", testKey, "fine")
	out, _ := os.OpenFile(records, os.O_WRONLY|os.O_APPEND, 0o644)
	out.WriteString("{not a record\n")
	out.Close()
	if rec := postFeedback(h, "GET", testKey, ""); rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "fine") {
		t.Fatalf("got %d %q", rec.Code, rec.Body.String())
	}
}

func TestFeedbackOnlyGetPostAndOnlyItsPath(t *testing.T) {
	h, _, records := testFeedback(t)
	for _, m := range []string{"HEAD", "PUT", "OPTIONS", "DELETE"} {
		rec := postFeedback(h, m, testKey, "x")
		if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "GET, POST" {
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
