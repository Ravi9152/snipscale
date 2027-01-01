package analytics

import "testing"

func TestParseUserAgent(t *testing.T) {
	cases := []struct {
		ua      string
		device  string
		browser string
		os      string
	}{
		{
			"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/130.0.0.0 Safari/537.36",
			"Desktop", "Chrome", "macOS",
		},
		{
			"Mozilla/5.0 (iPhone; CPU iPhone OS 18_0 like Mac OS X) AppleWebKit/605.1.15 Mobile/15E148 Safari/604.1",
			"Mobile", "Safari", "iOS",
		},
		{
			"curl/8.7.1",
			"API / Bot", "curl", "Other",
		},
		{
			"Mozilla/5.0 (X11; Linux x86_64; rv:131.0) Gecko/20100101 Firefox/131.0",
			"Desktop", "Firefox", "Linux",
		},
	}

	for _, tc := range cases {
		d, b, o := ParseUserAgent(tc.ua)
		if d != tc.device || b != tc.browser || o != tc.os {
			t.Errorf("ParseUserAgent(%q) = (%s, %s, %s), want (%s, %s, %s)",
				tc.ua, d, b, o, tc.device, tc.browser, tc.os)
		}
	}
}

func TestNormalizeReferrer(t *testing.T) {
	if got := NormalizeReferrer(""); got != "Direct" {
		t.Fatalf("got %q, want Direct", got)
	}
	if got := NormalizeReferrer("https://www.github.com/redis/redis"); got != "github.com" {
		t.Fatalf("got %q, want github.com", got)
	}
}

func TestHashIP(t *testing.T) {
	h1 := HashIP("192.0.2.1", "salt-a")
	h2 := HashIP("192.0.2.1", "salt-a")
	h3 := HashIP("192.0.2.1", "salt-b")
	if len(h1) != 16 {
		t.Fatalf("expected 16 hex chars, got %d", len(h1))
	}
	if h1 != h2 {
		t.Fatalf("expected deterministic hash")
	}
	if h1 == h3 {
		t.Fatalf("expected salt to alter hash")
	}
}
