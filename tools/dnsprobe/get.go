//go:build ignore

// Fetches each URL with Go's default HTTP client, to see whether Go trusts
// the certificate.
package main

import (
	"fmt"
	"net/http"
	"os"
	"time"
)

func main() {
	c := &http.Client{Timeout: 10 * time.Second}
	for _, u := range os.Args[1:] {
		resp, err := c.Get(u)
		if err != nil {
			fmt.Printf("%s err=%v\n", u, err)
			continue
		}
		resp.Body.Close()
		fmt.Printf("%s status=%d\n", u, resp.StatusCode)
	}
}
