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
	http.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("hanrel gate\n")) })
	_ = http.ListenAndServe(":"+port, nil) //nolint:gosec // gate fixture, not hanrel code
}
