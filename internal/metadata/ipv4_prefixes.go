package metadata

import (
	"encoding/binary"
	"net"
)

type ipv4PrefixGroup struct {
	mask uint32
	// Stores the first network index for each prefix, in the matcher's order.
	entries map[uint32]int
}

// indexIPv4 groups a longest-prefix-first network list by prefix length. A
// lookup checks each distinct mask once instead of scanning all its networks.
func indexIPv4(count int, networkAt func(int) *net.IPNet) []ipv4PrefixGroup {
	var groups []ipv4PrefixGroup
	for i := 0; i < count; i++ {
		network := networkAt(i)
		ip := network.IP.To4()
		if ip == nil {
			continue
		}
		_, bits := network.Mask.Size()
		if bits != 32 {
			// An IPv4-mapped IPv6 prefix participates in the original ordering
			// by its IPv6 mask length. Keep scanning for these configurations.
			return nil
		}
		mask := binary.BigEndian.Uint32(network.Mask)
		if len(groups) == 0 || groups[len(groups)-1].mask != mask {
			groups = append(groups, ipv4PrefixGroup{mask: mask, entries: make(map[uint32]int)})
		}
		entries := groups[len(groups)-1].entries
		key := binary.BigEndian.Uint32(ip) & mask
		if _, ok := entries[key]; !ok {
			entries[key] = i
		}
	}
	return groups
}

func lookupIPv4(groups []ipv4PrefixGroup, ip net.IP) (int, bool) {
	address := binary.BigEndian.Uint32(ip)
	for _, group := range groups {
		if i, ok := group.entries[address&group.mask]; ok {
			return i, true
		}
	}
	return 0, false
}
