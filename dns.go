package main

import (
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"strings"
	"time"
)

// lookupA asks server for name's IPv4 address. net.Resolver cannot be used:
// it answers from /etc/hosts even when given a custom DNS server.
func lookupA(ctx context.Context, server, name string) (net.IP, error) {
	id := uint16(rand.Uint32())
	q := binary.BigEndian.AppendUint16(nil, id)
	q = append(q, 0x01, 0x00, 0, 1, 0, 0, 0, 0, 0, 0) // recursion desired, one question
	for _, label := range strings.Split(strings.TrimSuffix(name, "."), ".") {
		q = append(append(q, byte(len(label))), label...)
	}
	q = append(q, 0, 0, 1, 0, 1) // end of name, type A, class IN

	conn, err := (&net.Dialer{}).DialContext(ctx, "udp", server)
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	buf := make([]byte, 1500)
	for attempt := 0; attempt < 3 && ctx.Err() == nil; attempt++ {
		deadline := time.Now().Add(2 * time.Second)
		if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
			deadline = d
		}
		conn.SetDeadline(deadline)
		if _, err = conn.Write(q); err != nil {
			continue
		}
		var n int
		if n, err = conn.Read(buf); err != nil {
			continue
		}
		if n < len(q) || binary.BigEndian.Uint16(buf) != id {
			err = errors.New("malformed reply")
			continue
		}
		if ip := firstA(buf[:n], len(q)); ip != nil {
			return ip, nil
		}
		err = fmt.Errorf("no A record (rcode %d)", buf[3]&0x0f)
	}
	return nil, fmt.Errorf("lookup %s via %s: %w", name, server, cmp.Or(err, ctx.Err()))
}

// firstA returns the first A record in the answers starting at off.
func firstA(msg []byte, off int) net.IP {
	for range binary.BigEndian.Uint16(msg[6:]) {
		// Skip the owner name: labels ending in zero or a compression pointer.
		for off < len(msg) && msg[off] != 0 && msg[off]&0xc0 != 0xc0 {
			off += int(msg[off]) + 1
		}
		if off >= len(msg) {
			return nil
		}
		if msg[off] == 0 {
			off++
		} else {
			off += 2
		}
		if off+10 > len(msg) {
			return nil
		}
		typ := binary.BigEndian.Uint16(msg[off:])
		size := int(binary.BigEndian.Uint16(msg[off+8:]))
		off += 10
		if off+size > len(msg) {
			return nil
		}
		if typ == 1 && size == 4 {
			return net.IP(msg[off : off+4])
		}
		off += size
	}
	return nil
}
