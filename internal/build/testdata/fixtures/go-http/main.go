package main

import (
	"net/http"
	"os"
)

func main() {
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	http.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("hello go\n")) })
	_ = http.ListenAndServe(":"+port, nil) //nolint:gosec // test fixture, not hanrel code
}
