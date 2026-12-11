package main

// Director feedback: POST /animation_feedback records whatever a director's
// browser sends, one line a post, and never parses it. The Christmas card's
// director mode sends it from its own site, through that site's proxy, so
// the post carries no log-in: a director key in the X-Director-Key header is
// the guard. The key lives in a file outside every repo, read on each post;
// a missing, unreadable, empty or loosely held key file refuses every post.
//
// GET /animation_feedback, with the same key, gives the records back as a
// JSON array of {time, body}, oldest first, each body still the string that
// was sent: the director's page finds its own notes in them. The answer is
// capped (maxFeedbackRecords, maxFeedbackBytes), keeping the newest; the
// X-Feedback-Left-Out header counts the older records it left out.
//
// No Origin check: the key is a header no form can set, so a page on
// another site could send it only after a CORS preflight, which this server
// never grants (an OPTIONS gets 405).

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const feedbackPath = "/animation_feedback"

// directorKeyHeader names the header that carries the director key.
const directorKeyHeader = "X-Director-Key"

// maxFeedback is the largest body a post may have, in bytes.
const maxFeedback = 64 * 1024

// maxFeedbackRecords is the most records a GET gives back, the newest.
const maxFeedbackRecords = 1000

// maxFeedbackBytes is the most body bytes a GET gives back, all its records'
// bodies together. The newest record always goes, whatever its size (at most
// maxFeedback); an older one that would pass this is left out, with every
// record older than it.
const maxFeedbackBytes = 2 * 1024 * 1024

// leftOutHeader names the header that counts the older records a GET left
// out under the caps; 0 when it gave them all.
const leftOutHeader = "X-Feedback-Left-Out"

// A FeedbackRecord is one line of the feedback file: when the post came, the
// browser's User-Agent, and the body exactly as sent, as a string.
type FeedbackRecord struct {
	Time      string `json:"time"`
	UserAgent string `json:"user_agent"`
	Body      string `json:"body"`
}

type feedback struct {
	keyFile string // the director key, one line
	records string // the JSONL file each post is appended to
	mu      sync.Mutex
}

// wrap serves feedbackPath ahead of h, so it needs no log-in; every other
// path goes to h.
func (f *feedback) wrap(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == feedbackPath {
			f.serve(w, r)
			return
		}
		h.ServeHTTP(w, r)
	})
}

// directorKey reads the key file. An error says why every post is refused.
func (f *feedback) directorKey() ([]byte, error) {
	info, err := os.Stat(f.keyFile)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", f.keyFile)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s is open to others (mode %o): chmod 600 it", f.keyFile, info.Mode().Perm())
	}
	b, err := os.ReadFile(f.keyFile)
	if err != nil {
		return nil, err
	}
	key := bytes.TrimSpace(b)
	if len(key) == 0 {
		return nil, fmt.Errorf("%s holds no key", f.keyFile)
	}
	return key, nil
}

func (f *feedback) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost && r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "GET or POST only", http.StatusMethodNotAllowed)
		return
	}
	key, err := f.directorKey()
	if err != nil {
		log.Printf("animation feedback refused: %v", err)
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	sent := []byte(r.Header.Get(directorKeyHeader))
	if len(sent) == 0 || subtle.ConstantTimeCompare(sent, key) != 1 {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if r.Method == http.MethodGet {
		f.serveRecords(w)
		return
	}
	if r.ContentLength > maxFeedback {
		http.Error(w, fmt.Sprintf("a post is at most %d bytes", maxFeedback), http.StatusRequestEntityTooLarge)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxFeedback))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			http.Error(w, fmt.Sprintf("a post is at most %d bytes", maxFeedback), http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "the post did not arrive whole", http.StatusBadRequest)
		return
	}
	rec := FeedbackRecord{Time: time.Now().UTC().Format(time.RFC3339Nano), UserAgent: r.UserAgent(), Body: string(body)}
	if err := f.append(rec); err != nil {
		http.Error(w, "the post was not saved", http.StatusInternalServerError)
		log.Print(err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// A sentRecord is one record as a GET gives it back: no user agent.
type sentRecord struct {
	Time string `json:"time"`
	Body string `json:"body"`
}

// serveRecords answers a GET whose key passed: the newest records under the
// caps, oldest first. No file yet is no records. A line that doesn't read as
// a record is a 500, named in the log: the file is this server's own.
func (f *feedback) serveRecords(w http.ResponseWriter) {
	recs, err := f.readRecords()
	if err != nil {
		log.Printf("animation feedback not read: %v", err)
		http.Error(w, "the records could not be read", http.StatusInternalServerError)
		return
	}
	kept, size := 0, 0
	for i := len(recs) - 1; i >= 0 && kept < maxFeedbackRecords; i-- {
		if kept > 0 && size+len(recs[i].Body) > maxFeedbackBytes {
			break
		}
		size += len(recs[i].Body)
		kept++
	}
	out := make([]sentRecord, 0, kept)
	for _, r := range recs[len(recs)-kept:] {
		out = append(out, sentRecord{Time: r.Time, Body: r.Body})
	}
	var buf strings.Builder
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(out); err != nil {
		http.Error(w, "the records could not be written", http.StatusInternalServerError)
		log.Print(err)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set(leftOutHeader, fmt.Sprint(len(recs)-kept))
	io.WriteString(w, buf.String())
}

// readRecords reads every line of the feedback file, oldest first.
func (f *feedback) readRecords() ([]FeedbackRecord, error) {
	f.mu.Lock()
	src, err := os.ReadFile(f.records)
	f.mu.Unlock()
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var recs []FeedbackRecord
	for n, line := range bytes.Split(src, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var r FeedbackRecord
		if err := json.Unmarshal(line, &r); err != nil {
			return nil, fmt.Errorf("%s:%d: %v", f.records, n+1, err)
		}
		recs = append(recs, r)
	}
	return recs, nil
}

// append adds one line to the feedback file, in one write, making its folder
// when it is missing.
func (f *feedback) append(rec FeedbackRecord) error {
	var line bytes.Buffer
	enc := json.NewEncoder(&line)
	enc.SetEscapeHTML(false) // the file is for reading: keep < and & as they are
	if err := enc.Encode(rec); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(f.records), 0o755); err != nil {
		return err
	}
	out, err := os.OpenFile(f.records, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	if _, err := out.Write(line.Bytes()); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// describe is the start-up log's line: where the key and the records are,
// and whether posts are refused. It never says the key.
func (f *feedback) describe() string {
	state := "posts and reads accepted with its key"
	if _, err := f.directorKey(); err != nil {
		state = "every post and read refused: " + strings.TrimSpace(err.Error())
	}
	return fmt.Sprintf("animation feedback: key file %s, %s; records in %s", f.keyFile, state, f.records)
}
