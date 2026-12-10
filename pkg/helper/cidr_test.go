package helper_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stackitcloud/gardener-extension-acl/pkg/helper"
)

var _ = DescribeTable("NormalizeCIDRs",
	func(input []string, expected []string) {
		Expect(helper.NormalizeCIDRs(input)).To(ConsistOf(expected))
	},

	Entry("removes invalid entries",
		[]string{"not-a-cidr", "1.2.3.4/32"},
		[]string{"1.2.3.4/32"},
	),
	Entry("removes duplicates",
		[]string{"10.0.0.0/8", "10.0.0.0/8"},
		[]string{"10.0.0.0/8"},
	),
	Entry("normalises host bits (net.ParseCIDR masks them)",
		[]string{"10.0.0.1/8"},
		[]string{"10.0.0.0/8"},
	),
	Entry("drops subnet when broader CIDR already present",
		[]string{"10.0.0.0/8", "10.1.2.0/24"},
		[]string{"10.0.0.0/8"},
	),
	Entry("keeps disjoint CIDRs",
		[]string{"10.0.0.0/8", "192.168.0.0/16"},
		[]string{"10.0.0.0/8", "192.168.0.0/16"},
	),
	Entry("drops all subsets when broad CIDR covers them",
		[]string{"10.1.0.0/16", "10.0.0.0/8", "10.2.3.0/24"},
		[]string{"10.0.0.0/8"},
	),
	Entry("empty input returns empty output",
		[]string{},
		[]string{},
	),
	Entry("all invalid returns empty output",
		[]string{"bad", "worse"},
		[]string{},
	),
	Entry("IPv6 valid entry is kept",
		[]string{"2001:db8::/32"},
		[]string{"2001:db8::/32"},
	),
	Entry("IPv6 subnet dropped when broader present",
		[]string{"2001:db8::/32", "2001:db8:1::/48"},
		[]string{"2001:db8::/32"},
	),
)
