package main

import (
	"fmt"
	"os"
	"runtime"
	"sync"
	"time"
)

func main() {
	fmt.Printf("hello from linux/%s, pid=%d args=%v\n", runtime.GOARCH, os.Getpid(), os.Args)
	var wg sync.WaitGroup
	results := make([]int, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			s := 0
			for j := 0; j < 1000000*(i+1); j++ {
				s += j % 7
			}
			results[i] = s
		}(i)
	}
	wg.Wait()
	fmt.Println("goroutines done:", results[7])
	time.Sleep(50 * time.Millisecond)
	if err := os.WriteFile("/tmp/x.txt", []byte("data\n"), 0644); err != nil {
		fmt.Println("write:", err)
	}
	b, err := os.ReadFile("/tmp/x.txt")
	fmt.Printf("read back %q %v\n", b, err)
	ents, _ := os.ReadDir("/")
	for _, e := range ents {
		fmt.Print(e.Name(), " ")
	}
	fmt.Println()
	h, _ := os.Hostname()
	fmt.Println("hostname:", h)
	os.Exit(3)
}
