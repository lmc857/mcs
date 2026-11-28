package sipserver

import (
	"crypto/hmac"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"hash"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/emiago/sipgo/sip"
)

// Authenticator issues and verifies SIP Digest challenges (RFC 7616 subset).
// Nonces are stateless: timestamp + HMAC, so restarts do not need shared state.
// The only state is a short-lived map used to reject replayed nonce-counts.
type Authenticator struct {
	Realm  string
	Secret string
	TTL    time.Duration

	ncMu      sync.Mutex
	ncSeen    map[string]nonceUse
	lastPrune time.Time
}

type nonceUse struct {
	nc uint32
	at time.Time
}

func NewAuthenticator(realm, secret string) *Authenticator {
	if realm == "" {
		realm = "mcs"
	}
	return &Authenticator{
		Realm:  realm,
		Secret: secret,
		TTL:    5 * time.Minute,
		ncSeen: map[string]nonceUse{},
	}
}

// Challenge returns a new Digest challenge. stale is set when the supplied
// nonce was cryptographically valid but outside its lifetime, so the client
// should retry with the new nonce instead of asking the user for credentials.
func (a *Authenticator) Challenge(stale ...bool) string {
	ts := time.Now().Unix()
	random := make([]byte, 8)
	if _, err := rand.Read(random); err != nil {
		// Extremely unlikely; a nanosecond value still keeps nonces distinct.
		random = []byte(strconv.FormatInt(time.Now().UnixNano(), 10))
	}
	payload := fmt.Sprintf("%d:%x", ts, random)
	mac := hmac.New(sha256.New, []byte(a.Secret))
	fmt.Fprint(mac, payload)
	raw := fmt.Sprintf("%s:%x", payload, mac.Sum(nil))
	nonce := base64.RawURLEncoding.EncodeToString([]byte(raw))
	suffix := ""
	if len(stale) > 0 && stale[0] {
		suffix = ", stale=true"
	}
	return fmt.Sprintf(`Digest realm=%q, nonce=%q, algorithm=MD5, qop="auth"%s`, a.Realm, nonce, suffix)
}

// nonceParts supports both the current ts:random:mac form and the older
// two-part ts:mac form, so a rolling restart does not invalidate all nonces.
func (a *Authenticator) nonceParts(nonce string) (ts int64, payload, mac string, ok bool) {
	raw, err := base64.RawURLEncoding.DecodeString(nonce)
	if err != nil {
		return 0, "", "", false
	}
	parts := strings.Split(string(raw), ":")
	switch len(parts) {
	case 2:
		ts, err = strconv.ParseInt(parts[0], 10, 64)
		if err != nil {
			return 0, "", "", false
		}
		return ts, parts[0], parts[1], true
	case 3:
		ts, err = strconv.ParseInt(parts[0], 10, 64)
		if err != nil {
			return 0, "", "", false
		}
		return ts, parts[0] + ":" + parts[1], parts[2], true
	default:
		return 0, "", "", false
	}
}

// nonceStatus distinguishes an invalid nonce from an expired-but-authentic
// nonce. The latter is returned with stale=true so the 401 can include
// stale=true (RFC 7616 section 3.3).
func (a *Authenticator) nonceStatus(nonce string) (ok, stale bool) {
	ts, payload, mac, parsed := a.nonceParts(nonce)
	if !parsed {
		return false, false
	}
	want := hmac.New(sha256.New, []byte(a.Secret))
	fmt.Fprint(want, payload)
	if !hmac.Equal([]byte(mac), []byte(hex.EncodeToString(want.Sum(nil)))) {
		return false, false
	}
	age := time.Since(time.Unix(ts, 0))
	if age < -time.Minute {
		return false, false
	}
	if age > a.TTL {
		return false, true
	}
	return true, false
}

func (a *Authenticator) validNonce(nonce string) bool {
	ok, _ := a.nonceStatus(nonce)
	return ok
}

// acceptNC rejects a replayed nonce-count for the same nonce/username.
func (a *Authenticator) acceptNC(nonce, username string, nc uint32) bool {
	a.ncMu.Lock()
	defer a.ncMu.Unlock()
	if a.ncSeen == nil {
		a.ncSeen = map[string]nonceUse{}
	}
	now := time.Now()
	if a.lastPrune.IsZero() || now.Sub(a.lastPrune) >= time.Minute {
		cutoff := now.Add(-2 * a.TTL)
		for key, used := range a.ncSeen {
			if used.at.Before(cutoff) {
				delete(a.ncSeen, key)
			}
		}
		a.lastPrune = now
	}
	key := nonce + "\x00" + username
	if prev, ok := a.ncSeen[key]; ok && nc <= prev.nc {
		return false
	}
	a.ncSeen[key] = nonceUse{nc: nc, at: now}
	return true
}

var authParamRE = regexp.MustCompile(`([a-zA-Z0-9_-]+)\s*=\s*(?:"([^"]*)"|([^,\s]+))`)

// ParseAuthorization extracts Digest parameters from an Authorization header value.
func ParseAuthorization(value string) map[string]string {
	value = strings.TrimSpace(value)
	if len(value) >= 6 && strings.EqualFold(value[:6], "digest") {
		value = strings.TrimSpace(value[6:])
	}
	params := map[string]string{}
	for _, m := range authParamRE.FindAllStringSubmatch(value, -1) {
		if m[2] != "" {
			params[strings.ToLower(m[1])] = m[2]
		} else {
			params[strings.ToLower(m[1])] = m[3]
		}
	}
	return params
}

// Verify checks a Digest Authorization header against the expected user/password.
// It returns (ok, stale). stale is true only when the nonce was authentic but
// expired, so the caller can issue 401 with stale=true.
func (a *Authenticator) Verify(header, method, requestURI, ext, password string) (bool, bool) {
	p := ParseAuthorization(header)
	if p["username"] == "" || p["response"] == "" || p["nonce"] == "" {
		return false, false
	}
	if p["username"] != ext {
		return false, false
	}
	if p["realm"] != a.Realm {
		return false, false
	}
	ok, stale := a.nonceStatus(p["nonce"])
	if !ok {
		return false, stale
	}
	// The server advertised qop="auth"; require the client to use it. The old
	// RFC 2069 three-part response is a downgrade and must not be accepted.
	qop := strings.TrimSpace(p["qop"])
	if !strings.EqualFold(qop, "auth") {
		return false, false
	}
	ncRaw := strings.TrimSpace(p["nc"])
	if len(ncRaw) != 8 {
		return false, false
	}
	nc, err := strconv.ParseUint(ncRaw, 16, 32)
	if err != nil {
		return false, false
	}
	cnonce := p["cnonce"]
	if cnonce == "" {
		return false, false
	}
	uri := p["uri"]
	if uri == "" {
		uri = requestURI
	}
	// RFC 7616 3.4: the digest-uri must identify the Request-URI. Compare the
	// address components (not the raw string) so a client that normalizes
	// params or omits the default port still works.
	if !sameDigestURI(uri, requestURI) {
		return false, false
	}
	got := DigestResponse(p["username"], password, a.Realm, p["nonce"], uri, method,
		qop, ncRaw, cnonce, p["algorithm"])
	if got == "" {
		return false, false
	}
	if subtle.ConstantTimeCompare([]byte(strings.ToLower(got)), []byte(strings.ToLower(p["response"]))) != 1 {
		return false, false
	}
	if !a.acceptNC(p["nonce"], p["username"], uint32(nc)) {
		return false, false
	}
	return true, false
}

func digestURIPort(u sip.Uri) int {
	if u.Port != 0 {
		return u.Port
	}
	if strings.EqualFold(u.Scheme, "sips") {
		return 5061
	}
	return 5060
}

func sameDigestURI(got, want string) bool {
	if got == want {
		return true
	}
	var a, b sip.Uri
	if sip.ParseUri(got, &a) != nil || sip.ParseUri(want, &b) != nil {
		return false
	}
	if !strings.EqualFold(a.Scheme, b.Scheme) || a.User != b.User || !strings.EqualFold(a.Host, b.Host) {
		return false
	}
	return digestURIPort(a) == digestURIPort(b)
}

// DigestResponse computes the RFC 2617/7616 response value.
func DigestResponse(username, password, realm, nonce, uri, method, qop, nc, cnonce, algorithm string) string {
	alg := strings.ToUpper(strings.TrimSpace(algorithm))
	if alg == "" {
		alg = "MD5"
	}
	var h func() hash.Hash
	switch alg {
	case "MD5", "MD5-SESS":
		h = md5.New
	case "SHA-256", "SHA-256-SESS":
		h = sha256.New
	default:
		return ""
	}
	H := func(parts ...string) string {
		hh := h()
		for i, p := range parts {
			if i > 0 {
				hh.Write([]byte(":"))
			}
			hh.Write([]byte(p))
		}
		return hex.EncodeToString(hh.Sum(nil))
	}

	ha1 := H(username, realm, password)
	if strings.HasSuffix(alg, "-SESS") {
		ha1 = H(ha1, nonce, cnonce)
	}
	ha2 := H(method, uri)
	if strings.EqualFold(qop, "auth-int") {
		// Not used by SIP clients in this project; keep explicit.
		return ""
	}
	if qop != "" {
		return H(ha1, nonce, nc, cnonce, qop, ha2)
	}
	return H(ha1, nonce, ha2)
}
