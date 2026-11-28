package sipserver

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func testDigestAuthorization(t *testing.T, a *Authenticator, username, password, uri, method string) string {
	t.Helper()
	challenge := ParseAuthorization(a.Challenge(false))
	realm, nonce := challenge["realm"], challenge["nonce"]
	if realm == "" || nonce == "" {
		t.Fatalf("bad challenge: %#v", challenge)
	}
	const nc = "00000001"
	const cnonce = "test-cnonce"
	response := DigestResponse(username, password, realm, nonce, uri, method, "auth", nc, cnonce, "MD5")
	if response == "" {
		t.Fatal("empty digest response")
	}
	return fmt.Sprintf(`Digest username=%q, realm=%q, nonce=%q, uri=%q, response=%q, algorithm=MD5, qop=auth, nc=%s, cnonce=%q`,
		username, realm, nonce, uri, response, nc, cnonce)
}

func TestDigestVerifySecurity(t *testing.T) {
	const (
		user = "1001"
		pass = "pass-1001"
		uri  = "sip:mcs.local"
	)
	a := NewAuthenticator("mcs", "test-secret")

	header := testDigestAuthorization(t, a, user, pass, uri, "REGISTER")
	ok, stale := a.Verify(header, "REGISTER", uri, user, pass)
	if !ok || stale {
		t.Fatalf("valid digest rejected: ok=%v stale=%v", ok, stale)
	}

	// Replaying the same nonce-count must fail.
	if ok, _ := a.Verify(header, "REGISTER", uri, user, pass); ok {
		t.Fatal("replayed nonce-count accepted")
	}

	// URI mismatch must fail even when the digest itself is otherwise valid.
	other := NewAuthenticator("mcs", "test-secret")
	badURI := testDigestAuthorization(t, other, user, pass, "sip:evil.example", "REGISTER")
	if ok, _ := other.Verify(badURI, "REGISTER", uri, user, pass); ok {
		t.Fatal("digest for another Request-URI accepted")
	}

	// Missing qop/nc (RFC 2069 downgrade) must fail.
	legacyAuth := NewAuthenticator("mcs", "test-secret")
	challenge := ParseAuthorization(legacyAuth.Challenge(false))
	legacyResponse := DigestResponse(user, pass, challenge["realm"], challenge["nonce"], uri, "REGISTER", "", "", "", "MD5")
	legacy := fmt.Sprintf(`Digest username=%q, realm=%q, nonce=%q, uri=%q, response=%q, algorithm=MD5`,
		user, challenge["realm"], challenge["nonce"], uri, legacyResponse)
	if ok, _ := legacyAuth.Verify(legacy, "REGISTER", uri, user, pass); ok {
		t.Fatal("RFC 2069 downgrade without qop accepted")
	}

	// Expired but authentic nonce must report stale, not just invalid.
	staleAuth := NewAuthenticator("mcs", "test-secret")
	staleAuth.TTL = -time.Second
	staleHeader := testDigestAuthorization(t, staleAuth, user, pass, uri, "REGISTER")
	ok, stale = staleAuth.Verify(staleHeader, "REGISTER", uri, user, pass)
	if ok || !stale {
		t.Fatalf("expired nonce: ok=%v stale=%v, want false/true", ok, stale)
	}
	if !strings.Contains(staleAuth.Challenge(true), "stale=true") {
		t.Fatal("stale challenge does not contain stale=true")
	}

	// nc must be 8 hex digits.
	ncAuth := NewAuthenticator("mcs", "test-secret")
	challenge = ParseAuthorization(ncAuth.Challenge(false))
	ncResp := DigestResponse(user, pass, challenge["realm"], challenge["nonce"], uri, "REGISTER", "auth", "1", "c", "MD5")
	ncHeader := fmt.Sprintf(`Digest username=%q, realm=%q, nonce=%q, uri=%q, response=%q, algorithm=MD5, qop=auth, nc=1, cnonce="c"`,
		user, challenge["realm"], challenge["nonce"], uri, ncResp)
	if ok, _ := ncAuth.Verify(ncHeader, "REGISTER", uri, user, pass); ok {
		t.Fatal("non-8-digit nc accepted")
	}

	// Two challenges must not share a nonce (otherwise replay tracking collides).
	n1 := ParseAuthorization(a.Challenge(false))["nonce"]
	n2 := ParseAuthorization(a.Challenge(false))["nonce"]
	if n1 == n2 {
		t.Fatal("two challenges reused the same nonce")
	}

	// A client that omits the default port or extra URI params is still the
	// same digest-uri resource.
	paramAuth := NewAuthenticator("mcs", "test-secret")
	paramHeader := testDigestAuthorization(t, paramAuth, user, pass, "sip:mcs.local:5060;transport=udp", "REGISTER")
	if ok, _ := paramAuth.Verify(paramHeader, "REGISTER", "sip:mcs.local", user, pass); !ok {
		t.Fatal("equivalent digest-uri rejected")
	}
}
