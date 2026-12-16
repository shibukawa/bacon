// e2eapp is the server of the end-to-end tests of bacontest, built into an
// image FROM scratch so that the tests pull nothing. It keeps values in
// memory and appends them to a file, so that a copy shows both its memory
// and its files.
//
//	e2eapp serve         HTTP on :8080: GET and PUT /kv/KEY
//	e2eapp set KEY VALUE as a client of the server in the container
//	e2eapp get KEY       prints the value; exit code 1 if there is none
//	e2eapp ping          exit code 0 if the server answers
package main

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
)

const journal = "/data/journal"

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: e2eapp serve | set KEY VALUE | get KEY | ping")
		os.Exit(2)
	}
	switch os.Args[1] {
	case "serve":
		serve()
	case "set":
		req, _ := http.NewRequest("PUT", "http://127.0.0.1:8080/kv/"+os.Args[2], strings.NewReader(os.Args[3]))
		exit(http.DefaultClient.Do(req))
	case "get":
		res, err := http.Get("http://127.0.0.1:8080/kv/" + os.Args[2])
		if err == nil && res.StatusCode == 200 {
			io.Copy(os.Stdout, res.Body)
			fmt.Println()
		}
		exit(res, err)
	case "ping":
		exit(http.Get("http://127.0.0.1:8080/kv/"))
	}
}

func exit(res *http.Response, err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if res.StatusCode >= 300 {
		os.Exit(1)
	}
	os.Exit(0)
}

func serve() {
	var mu sync.Mutex
	kv := map[string]string{}
	http.HandleFunc("/kv/{key...}", func(w http.ResponseWriter, r *http.Request) {
		key := r.PathValue("key")
		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case "PUT":
			b, _ := io.ReadAll(r.Body)
			kv[key] = string(b)
			f, err := os.OpenFile(journal, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
			if err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			fmt.Fprintf(f, "%s=%s\n", key, b)
			f.Close()
			fmt.Println("set", key)
		case "GET":
			if key == "" { // ping
				return
			}
			if key == "journal" { // what the file says
				b, _ := os.ReadFile(journal)
				w.Write(b)
				return
			}
			v, ok := kv[key]
			if !ok {
				http.NotFound(w, r)
				return
			}
			io.WriteString(w, v)
		}
	})
	ln, err := net.Listen("tcp", ":8080")
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	fmt.Println("listening on :8080")
	http.Serve(ln, nil)
}
