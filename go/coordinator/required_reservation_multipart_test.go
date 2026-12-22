package main

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// intentMultipartStore models only the S3 calls made by these route tests.
type intentMultipartStore struct {
	mu          sync.Mutex
	objects     map[string]int64
	uploads     int
	aborts      int
	barrier     chan struct{}
	entered     chan struct{}
	blockCreate bool
	failCreate  bool
}

func (s *intentMultipartStore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	switch {
	case r.Method == "POST" && r.URL.Query().Has("uploads"):
		s.uploads++
		n := s.uploads
		barrier := s.barrier
		blocked := s.blockCreate
		if blocked && n == 1 {
			close(s.entered)
		}
		fail := s.failCreate
		s.mu.Unlock()
		if blocked {
			select {
			case <-barrier:
			case <-time.After(5 * time.Second):
			}
		}
		if fail {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		fmt.Fprintf(w, "<InitiateMultipartUploadResult><UploadId>upload-%d</UploadId></InitiateMultipartUploadResult>", n)
	case r.Method == "POST" && r.URL.Query().Has("uploadId"):
		s.objects[r.URL.Path] = 10
		s.mu.Unlock()
		fmt.Fprint(w, "<CompleteMultipartUploadResult/>")
	case r.Method == "HEAD":
		n, ok := s.objects[r.URL.Path]
		s.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(n))
	case r.Method == "PUT":
		src, _ := url.PathUnescape(r.Header.Get("x-amz-copy-source"))
		n, ok := s.objects["/"+strings.TrimPrefix(src, "/")]
		if ok {
			s.objects[r.URL.Path] = n
		}
		s.mu.Unlock()
		if !ok {
			w.WriteHeader(404)
			return
		}
		fmt.Fprint(w, "<CopyObjectResult/>")
	case r.Method == "DELETE" && r.URL.Query().Has("uploadId"):
		s.aborts++
		s.mu.Unlock()
		w.WriteHeader(204)
	case r.Method == "DELETE":
		delete(s.objects, r.URL.Path)
		s.mu.Unlock()
		w.WriteHeader(204)
	default:
		s.mu.Unlock()
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}
