//go:build ignore

package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"time"
)

func main() {
	for _, h := range os.Args[1:] {
		t := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		a, err := net.DefaultResolver.LookupHost(ctx, h)
		cancel()
		fmt.Printf("%-24s %v err=%v (%v)\n", h, a, err, time.Since(t).Round(time.Millisecond))
	}
}
