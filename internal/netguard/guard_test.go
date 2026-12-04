package netguard

import (
	"errors"
	"net/netip"
	"net/url"
	"strings"
	"testing"
)

func TestCheckAddrBlocksMetadataAndRespectsPrivateToggle(t *testing.T) {
	for _, blocked := range []string{"169.254.169.254", "169.254.0.1", "fe80::1", "0.0.0.0", "::", "224.0.0.1"} {
		if err := CheckAddr(netip.MustParseAddr(blocked)); !errors.Is(err, ErrBlockedTarget) {
			t.Fatalf("expected %s to be blocked, got %v", blocked, err)
		}
	}
	for _, allowed := range []string{"127.0.0.1", "::1", "10.0.0.1", "192.168.1.1", "1.1.1.1"} {
		if err := CheckAddr(netip.MustParseAddr(allowed)); err != nil {
			t.Fatalf("expected %s to be allowed by default, got %v", allowed, err)
		}
	}
	t.Setenv("UPTIMENEST_BLOCK_PRIVATE_TARGETS", "true")
	for _, blocked := range []string{"127.0.0.1", "::1", "10.0.0.1", "192.168.1.1", "fc00::1"} {
		if err := CheckAddr(netip.MustParseAddr(blocked)); !errors.Is(err, ErrBlockedTarget) {
			t.Fatalf("expected %s to be blocked with toggle, got %v", blocked, err)
		}
	}
	if err := CheckAddr(netip.MustParseAddr("1.1.1.1")); err != nil {
		t.Fatalf("expected public IP to remain allowed, got %v", err)
	}
}

func TestSanitizeURLErrorRedactsQueryAndUser(t *testing.T) {
	orig := &url.Error{Op: "Get", URL: "https://user:pass@api.example.com/v1?api_key=secret-123", Err: errors.New("timeout")}
	sanitized := SanitizeURLError(orig)
	msg := sanitized.Error()
	if strings.Contains(msg, "secret-123") || strings.Contains(msg, "pass") {
		t.Fatalf("sensitive info leaked in error: %s", msg)
	}
	if !strings.Contains(msg, "api.example.com/v1") {
		t.Fatalf("unexpected sanitized error: %s", msg)
	}
}
