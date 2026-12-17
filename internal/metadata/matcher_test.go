package metadata

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestLoadedMatchersPublishIPv4Prefixes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "metadata.yaml")
	require.NoError(t, os.WriteFile(path, []byte("locations:\n  - network: 0.0.0.0/0\n    location: fallback\n  - network: 10.1.2.0/24\n    location: specific\n  - network: 2001:db8::/32\n    location: ipv6\n"), 0600))
	staged, err := NewLocationMatcher(path, zap.NewNop())
	require.NoError(t, err)
	live := NewEmptyLocationMatcher(zap.NewNop())
	live.ReplaceFrom(staged)
	require.Equal(t, "specific", live.Lookup("::ffff:10.1.2.3").Location)
	require.Equal(t, "fallback", live.Lookup("192.0.2.1").Location)
	require.Equal(t, "ipv6", live.Lookup("2001:db8::1").Location)
	require.Len(t, live.ipv4Prefixes, 2)
}

func BenchmarkLoadedRoleLookup(b *testing.B) {
	var data strings.Builder
	data.WriteString("roles:\n")
	for i := 0; i < 4096; i++ {
		fmt.Fprintf(&data, "  - network: 10.%d.%d.0/24\n    role: service\n", i/256, i%256)
	}
	path := filepath.Join(b.TempDir(), "roles.yaml")
	require.NoError(b, os.WriteFile(path, []byte(data.String()), 0600))
	matcher, err := NewRoleMatcher(path, zap.NewNop())
	require.NoError(b, err)
	b.Run("indexed", func(b *testing.B) {
		for b.Loop() {
			matcher.GetRole("192.0.2.1")
		}
	})
	matcher.ipv4Prefixes = nil
	b.Run("linear", func(b *testing.B) {
		for b.Loop() {
			matcher.GetRole("192.0.2.1")
		}
	})
}

func newTestMatcherLogger(t *testing.T) *zap.Logger {
	logger, err := zap.NewDevelopment()
	if err != nil {
		t.Fatal(err)
	}
	return logger
}

func TestLocationMatcher_BestMatch(t *testing.T) {
	// Create test data similar to Python version
	matcher := NewEmptyLocationMatcher(newTestMatcherLogger(t))
	matcher.networks = []netWithLocation{
		{network: mustParseCIDR("10.179.64.0/22"), location: "DWH"},
		{network: mustParseCIDR("10.179.64.32/32"), location: "IX-M5-SM13"},
		{network: mustParseCIDR("10.179.65.31/32"), location: "IX-M5-SM13"},
	}

	// Sort to ensure best-match order (as Load does)
	// Note: sorting is done in Load(), this is just for test setup

	// Test best-match: /32 should win over /22
	location := matcher.GetLocation("10.179.64.32")
	assert.Equal(t, "IX-M5-SM13", location)

	// Test /22 match
	location = matcher.GetLocation("10.179.64.100")
	assert.Equal(t, "DWH", location)

	// Test unknown
	location = matcher.GetLocation("192.168.1.1")
	assert.Equal(t, "unknown", location)
}

func TestRoleMatcher_BestMatch(t *testing.T) {
	matcher := NewEmptyRoleMatcher(newTestMatcherLogger(t))
	matcher.networks = []netWithRole{
		{network: mustParseCIDR("10.179.64.0/22"), role: "dwh-storage"},
		{network: mustParseCIDR("10.179.64.32/32"), role: "s3-dwh05"},
		{network: mustParseCIDR("10.179.65.31/32"), role: "dwh-lb"},
	}

	// Test best-match: /32 should win over /22
	role := matcher.GetRole("10.179.64.32")
	assert.Equal(t, "s3-dwh05", role)

	// Test /22 match
	role = matcher.GetRole("10.179.64.100")
	assert.Equal(t, "dwh-storage", role)

	// Test unknown
	role = matcher.GetRole("192.168.1.1")
	assert.Equal(t, "unknown", role)
}

func TestLocationMatcher_Count(t *testing.T) {
	matcher := NewEmptyLocationMatcher(newTestMatcherLogger(t))
	assert.Equal(t, 0, matcher.Count())

	matcher.networks = []netWithLocation{
		{network: mustParseCIDR("10.0.0.0/8"), location: "test"},
	}
	assert.Equal(t, 1, matcher.Count())
}

func TestRoleMatcher_Count(t *testing.T) {
	matcher := NewEmptyRoleMatcher(newTestMatcherLogger(t))
	assert.Equal(t, 0, matcher.Count())

	matcher.networks = []netWithRole{
		{network: mustParseCIDR("10.0.0.0/8"), role: "test"},
	}
	assert.Equal(t, 1, matcher.Count())
}

func TestLocationMatcher_GetHostname(t *testing.T) {
	matcher := NewEmptyLocationMatcher(newTestMatcherLogger(t))
	matcher.networks = []netWithLocation{
		{network: mustParseCIDR("10.179.65.31/32"), location: "IX-M5-SM13", hostname: "dwh-lb-01"},
		{network: mustParseCIDR("10.179.65.32/32"), location: "unknown", hostname: "dwh-lb-02"},
		{network: mustParseCIDR("10.179.64.0/22"), location: "DWH"},
	}

	// Test with hostname
	hostname := matcher.GetHostname("10.179.65.31")
	assert.Equal(t, "dwh-lb-01", hostname)
	hostname = matcher.GetHostname("10.179.65.32")
	assert.Equal(t, "dwh-lb-02", hostname)

	// Test without hostname (returns location)
	hostname = matcher.GetHostname("10.179.64.32")
	assert.Equal(t, "DWH", hostname)

	// Test unknown
	hostname = matcher.GetHostname("192.168.1.1")
	assert.Equal(t, "", hostname)
}

func TestLocationMatcher_InvalidIP(t *testing.T) {
	matcher := NewEmptyLocationMatcher(newTestMatcherLogger(t))
	matcher.networks = []netWithLocation{
		{network: mustParseCIDR("10.0.0.0/8"), location: "test"},
	}

	location := matcher.GetLocation("invalid-ip")
	assert.Equal(t, "unknown", location)
}

func TestRoleMatcher_InvalidIP(t *testing.T) {
	matcher := NewEmptyRoleMatcher(newTestMatcherLogger(t))
	matcher.networks = []netWithRole{
		{network: mustParseCIDR("10.0.0.0/8"), role: "test"},
	}

	role := matcher.GetRole("invalid-ip")
	assert.Equal(t, "unknown", role)
}

// Test that sorting works correctly (most specific first)
func TestLocationMatcher_Sorting(t *testing.T) {
	matcher := NewEmptyLocationMatcher(newTestMatcherLogger(t))
	matcher.networks = []netWithLocation{
		{network: mustParseCIDR("10.0.0.0/8"), location: "broad"},
		{network: mustParseCIDR("10.179.64.32/32"), location: "specific"},
		{network: mustParseCIDR("10.179.64.0/24"), location: "medium"},
	}

	// Manually sort to verify the logic
	sort.Slice(matcher.networks, func(i, j int) bool {
		iLen, _ := matcher.networks[i].network.Mask.Size()
		jLen, _ := matcher.networks[j].network.Mask.Size()
		return iLen > jLen
	})

	// Verify order: /32, /24, /8
	assert.Equal(t, "specific", matcher.networks[0].location)
	assert.Equal(t, "medium", matcher.networks[1].location)
	assert.Equal(t, "broad", matcher.networks[2].location)
}
