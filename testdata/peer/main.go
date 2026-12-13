// Command peer tests connections between containers. "peer serve" answers on
// TCP and UDP port 7000 with the addresses it sees. "peer ask HOST:PORT..."
// prints its own addresses and the answers.
package main

import (
	"fmt"
	"io"
	"net"
	"os"
	"time"
)

func main() {
	addrs, err := net.InterfaceAddrs()
	check(err)
	fmt.Println("addresses", addrs)
	if os.Args[1] == "serve" {
		ln, err := net.Listen("tcp", ":7000")
		check(err)
		pc, err := net.ListenPacket("udp", ":7000")
		check(err)
		go func() {
			b := make([]byte, 100)
			for {
				_, from, err := pc.ReadFrom(b)
				check(err)
				fmt.Fprint(writerTo{pc, from}, "from ", host(from))
			}
		}()
		fmt.Println("ready")
		for {
			c, err := ln.Accept()
			check(err)
			fmt.Fprint(c, "at ", host(c.LocalAddr()), " from ", host(c.RemoteAddr()))
			c.Close()
		}
	}
	for _, a := range os.Args[2:] {
		for _, proto := range []string{"tcp", "udp"} {
			c, err := net.DialTimeout(proto, a, 5*time.Second)
			if err != nil {
				fmt.Println(proto, a, "error")
				continue
			}
			c.SetDeadline(time.Now().Add(5 * time.Second))
			var b []byte
			if proto == "udp" {
				c.Write([]byte("?"))
				b = make([]byte, 100)
				n, _ := c.Read(b)
				b = b[:n]
			} else {
				b, _ = io.ReadAll(c)
			}
			fmt.Printf("%s %s: %s\n", proto, a, b)
			c.Close()
		}
	}
}

type writerTo struct {
	pc net.PacketConn
	to net.Addr
}

func (w writerTo) Write(b []byte) (int, error) { return w.pc.WriteTo(b, w.to) }

func host(a net.Addr) string {
	h, _, _ := net.SplitHostPort(a.String())
	return h
}

func check(err error) {
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
}
