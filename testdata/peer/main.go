// Command peer tests connections between containers. "peer serve" answers on
// TCP and UDP port 7000 with the addresses it sees. "peer ask HOST:PORT..."
// prints its own addresses and the answers. "peer share HOST:PORT..." does the
// same in a container that shares the network of a "peer serve": port 7000 is
// taken there, so it then answers on port 7001. It asks once a line comes on
// its standard input: the answers to its datagrams find their way back only
// once the other container knows it.
package main

import (
	"bufio"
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
	port := ":7000"
	if os.Args[1] == "share" {
		_, terr := net.Listen("tcp", port)
		_, uerr := net.ListenPacket("udp", port)
		fmt.Println("taken:", terr != nil, uerr != nil)
		port = ":7001"
		bufio.NewReader(os.Stdin).ReadString('\n')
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
				for range 5 { // datagrams get lost, as while the other end gets to know this one
					c.Write([]byte("?"))
					c.SetDeadline(time.Now().Add(time.Second))
					b = make([]byte, 100)
					n, err := c.Read(b)
					b = b[:n]
					if err == nil {
						break
					}
				}
			} else {
				b, _ = io.ReadAll(c)
			}
			fmt.Printf("%s %s: %s\n", proto, a, b)
			c.Close()
		}
	}
	if os.Args[1] != "ask" {
		ln, err := net.Listen("tcp", port)
		check(err)
		pc, err := net.ListenPacket("udp", port)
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
