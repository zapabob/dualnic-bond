package main

import (
	"net/http"
	"os"
)

func newTestHeader(m map[string][]string) http.Header {
	h := http.Header{}
	for k, vs := range m {
		for _, v := range vs {
			h.Add(k, v)
		}
	}
	return h
}

func writeFile(path, content string) error {
	return os.WriteFile(path, []byte(content), 0o600)
}
