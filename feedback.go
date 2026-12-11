package main

// Director feedback: POST /animation_feedback records whatever a director's
// browser sends, one line a post, and never parses it. The Christmas card's
// director mode sends it from its own site, through that site's proxy, so
// the post carries no log-in: a director key in the X-Director-Key header is
// the guard. The key lives in a file outside every repo, read on each post;
// a missing, unreadable, short or loosely held key file refuses every post.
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

// minDirectorKey is the shortest key the server accepts, in bytes; a shorter
// one refuses every post, as a missing one does.
const minDirectorKey = 16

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
	if len(key) < minDirectorKey {
		return nil, fmt.Errorf("%s holds a key shorter than %d bytes", f.keyFile, minDirectorKey)
	}
	return key, nil
}

func (f *feedback) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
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
	state := "posts accepted with its key"
	if _, err := f.directorKey(); err != nil {
		state = "every post refused: " + strings.TrimSpace(err.Error())
	}
	return fmt.Sprintf("animation feedback: key file %s, %s; records in %s", f.keyFile, state, f.records)
}
