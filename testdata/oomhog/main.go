// Command oomhog takes memory until the kernel kills it, or with an
// argument exits at once.
package main

import "os"

func main() {
	if len(os.Args) > 1 {
		return
	}
	var keep [][]byte
	for {
		b := make([]byte, 1<<20)
		for i := 0; i < len(b); i += 4096 {
			b[i] = 1
		}
		keep = append(keep, b)
	}
}
