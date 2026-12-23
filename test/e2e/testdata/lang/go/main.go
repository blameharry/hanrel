package main

import (
	"io"
	"log"
	"net/http"
	"os"
)

func main() {
	http.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "hello go") })
	log.Fatal(http.ListenAndServe(":"+os.Getenv("PORT"), nil))
}
