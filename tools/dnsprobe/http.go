//go:build ignore

package main

import (
	"fmt"
	"log"
	"net/http"
)

func main() {
	log.Fatal(http.ListenAndServe("127.0.0.1:18080", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.Printf("http host=%s ua=%s", r.Host, r.UserAgent())
		fmt.Fprintf(w, "<title>tct-probe %s</title>tct-probe host=%s\n", r.Host, r.Host)
	})))
}
