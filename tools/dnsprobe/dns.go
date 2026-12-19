//go:build ignore

// Minimal DNS server for probing macOS /etc/resolver, Windows NRPT and Linux
// systemd-resolved behaviour.
// *.bacon.local (and bacon.local) -> A 127.0.0.1 (or -a); AAAA -> NOERROR empty; others -> NXDOMAIN.
package main

import (
	"encoding/binary"
	"flag"
	"log"
	"net"
	"strings"
)

func parseName(b []byte, off int) (string, int, bool) {
	var labels []string
	for {
		if off >= len(b) {
			return "", 0, false
		}
		l := int(b[off])
		off++
		if l == 0 {
			break
		}
		if l&0xC0 != 0 || off+l > len(b) {
			return "", 0, false
		}
		labels = append(labels, string(b[off:off+l]))
		off += l
	}
	return strings.Join(labels, "."), off, true
}

func main() {
	addr := flag.String("addr", "127.0.0.1:15353", "listen address")
	answer := flag.String("a", "127.0.0.1", "IPv4 address to answer A queries with")
	flag.Parse()
	ip := net.ParseIP(*answer).To4()
	if ip == nil {
		log.Fatalf("-a %s: not an IPv4 address", *answer)
	}
	pc, err := net.ListenPacket("udp", *addr)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("listening %s", *addr)
	buf := make([]byte, 1500)
	for {
		n, from, err := pc.ReadFrom(buf)
		if err != nil || n < 12 {
			continue
		}
		q := buf[:n]
		name, end, ok := parseName(q, 12)
		if !ok || end+4 > n {
			continue
		}
		qtype := binary.BigEndian.Uint16(q[end:])
		lname := strings.ToLower(name)
		match := lname == "bacon.local" || strings.HasSuffix(lname, ".bacon.local")
		log.Printf("query from=%s name=%s type=%d match=%v", from, name, qtype, match)

		resp := make([]byte, 0, 512)
		resp = append(resp, q[0], q[1])
		flags := uint16(0x8400) | (binary.BigEndian.Uint16(q[2:]) & 0x0100) // QR|AA|RD
		if !match {
			flags |= 3 // NXDOMAIN
		}
		ancount := uint16(0)
		if match && qtype == 1 {
			ancount = 1
		}
		resp = binary.BigEndian.AppendUint16(resp, flags)
		resp = binary.BigEndian.AppendUint16(resp, 1)
		resp = binary.BigEndian.AppendUint16(resp, ancount)
		resp = binary.BigEndian.AppendUint16(resp, 0)
		resp = binary.BigEndian.AppendUint16(resp, 0)
		resp = append(resp, q[12:end+4]...)
		if ancount == 1 {
			resp = append(resp, 0xC0, 0x0C, 0, 1, 0, 1, 0, 0, 0, 5, 0, 4, ip[0], ip[1], ip[2], ip[3])
		}
		pc.WriteTo(resp, from)
	}
}
