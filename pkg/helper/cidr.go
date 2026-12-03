package helper

import (
	"net"
	"slices"
)

// NormalizeCIDRs removes invalid entries, deduplicates, and drops CIDRs that
// are subnets of a broader CIDR already present in the list.
func NormalizeCIDRs(cidrs []string) []string {
	// Parse and deduplicate.
	seen := map[string]struct{}{}
	var nets []*net.IPNet
	for _, s := range cidrs {
		_, network, err := net.ParseCIDR(s)
		if err != nil {
			continue
		}
		key := network.String()
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		nets = append(nets, network)
	}

	// Sort broadest first (shortest prefix length first).
	slices.SortFunc(nets, func(a, b *net.IPNet) int {
		aOnes, _ := a.Mask.Size()
		bOnes, _ := b.Mask.Size()
		return aOnes - bOnes
	})

	// Keep a network only if no already-accepted network contains it.
	var accepted []*net.IPNet
	for _, n := range nets {
		covered := false
		for _, a := range accepted {
			if a.Contains(n.IP) {
				covered = true
				break
			}
		}
		if !covered {
			accepted = append(accepted, n)
		}
	}

	result := make([]string, len(accepted))
	for i, n := range accepted {
		result[i] = n.String()
	}
	return result
}
