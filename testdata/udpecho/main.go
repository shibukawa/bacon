// udpecho answers each datagram on UDP port 5353 with its text and where it
// came from, for the test of published UDP ports.
package main

import (
	"fmt"
	"net"
	"os"
)

func main() {
	c, err := net.ListenUDP("udp", &net.UDPAddr{Port: 5353})
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	fmt.Println("ready")
	buf := make([]byte, 2048)
	for {
		n, from, err := c.ReadFromUDPAddrPort(buf)
		if err != nil {
			fmt.Println(err)
			os.Exit(1)
		}
		c.WriteToUDPAddrPort(fmt.Appendf(nil, "%s from %s", buf[:n], from.Addr().Unmap()), from)
	}
}
