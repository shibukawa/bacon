//go:build ignore

package main

import (
	"flag"
	"fmt"
	"log"
	"net/http"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:18080", "listen address")
	flag.Parse()
	log.Printf("listening %s", *addr)
	log.Fatal(http.ListenAndServe(*addr, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.Printf("http host=%s ua=%s", r.Host, r.UserAgent())
		fmt.Fprintf(w, "<title>bacon-probe %s</title>bacon-probe host=%s\n", r.Host, r.Host)
	})))
}
