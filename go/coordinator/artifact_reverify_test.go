package main

import (
	"net/http"
	"strconv"
	"strings"
	"sync"
)

// fakeS3: a path-style store that keeps object sizes only (HEAD, copy PUT, DELETE).
type fakeS3 struct {
	mu      sync.Mutex
	objects map[string]int64
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.Method {
	case "HEAD":
		n, ok := f.objects[r.URL.Path]
		if !ok {
			w.WriteHeader(404)
			return
		}
		w.Header().Set("Content-Length", strconv.FormatInt(n, 10))
	case "DELETE":
		delete(f.objects, r.URL.Path)
		w.WriteHeader(204)
	case "PUT":
		src := "/" + strings.TrimPrefix(r.Header.Get("x-amz-copy-source"), "/")
		n, ok := f.objects[src]
		if !ok {
			w.WriteHeader(404)
			w.Write([]byte("<Error><Code>NoSuchKey</Code></Error>"))
			return
		}
		f.objects[r.URL.Path] = n
		w.Write([]byte("<CopyObjectResult></CopyObjectResult>"))
	default:
		w.WriteHeader(405)
	}
}

func (f *fakeS3) put(path string, n int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.objects[path] = n
}

func (f *fakeS3) del(path string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.objects, path)
}

func (f *fakeS3) has(path string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.objects[path]
	return ok
}
