package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCoreImageHealthProbe(t *testing.T) {
	for _, status := range []int{200, 307, 503} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", "/other")
			w.WriteHeader(status)
		}))
		err := checkCoreHealth(server.URL)
		server.Close()
		if (err == nil) != (status == 200) {
			t.Fatal(status, err)
		}
	}
}
