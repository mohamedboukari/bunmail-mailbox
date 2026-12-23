package ingest

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strconv"
	"sync"
	"time"
)

// Verifier checks that a webhook request was signed by BunMail, recently, and
// was not received before.
//
// BunMail signs each delivery attempt with HMAC-SHA256 over
// "<timestamp>.<raw body>", keyed with the webhook's signing secret, and
// sends the hex digest in X-BunMail-Signature and the Unix seconds in
// X-BunMail-Timestamp (BunMail docs/webhooks.md). A retry is signed again
// with a fresh timestamp, so its signature differs from the first attempt's.
type Verifier struct {
	secret    []byte
	tolerance time.Duration
	now       func() time.Time

	mutex sync.Mutex
	// seen maps an accepted signature to the moment its timestamp leaves the
	// tolerance window. After that the timestamp check refuses it, so the
	// entry can go.
	seen map[[sha256.Size]byte]time.Time
}

// NewVerifier returns a Verifier for one signing secret. tolerance is how far
// a timestamp may be from the local clock, in either direction. now is the
// clock (time.Now in production).
func NewVerifier(secret string, tolerance time.Duration, now func() time.Time) *Verifier {
	return &Verifier{
		secret:    []byte(secret),
		tolerance: tolerance,
		now:       now,
		seen:      make(map[[sha256.Size]byte]time.Time),
	}
}

// CheckTimestamp parses the timestamp header and checks it against the
// tolerance window. It needs no body, so the handler calls it before reading
// one.
func (v *Verifier) CheckTimestamp(timestamp string) (time.Time, error) {
	seconds, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil {
		return time.Time{}, ErrBadTimestamp
	}
	signedAt := time.Unix(seconds, 0)
	if age := v.now().Sub(signedAt); age > v.tolerance || age < -v.tolerance {
		return time.Time{}, ErrStaleTimestamp
	}
	return signedAt, nil
}

// Verify checks the timestamp, the signature over the exact body bytes, and
// that this signature was not accepted before. A request that passes is
// remembered, so the same request is refused the next time.
func (v *Verifier) Verify(timestamp, signature string, body []byte) error {
	signedAt, err := v.CheckTimestamp(timestamp)
	if err != nil {
		return err
	}

	var given [sha256.Size]byte
	if n, err := hex.Decode(given[:], []byte(signature)); err != nil || n != sha256.Size {
		return ErrBadSignature
	}

	mac := hmac.New(sha256.New, v.secret)
	mac.Write([]byte(timestamp))
	mac.Write([]byte{'.'})
	mac.Write(body)
	// hmac.Equal compares in constant time.
	if !hmac.Equal(given[:], mac.Sum(nil)) {
		return ErrBadSignature
	}

	// Only correctly signed requests reach this point, so an attacker cannot
	// fill the map: its size follows BunMail's own delivery rate.
	v.mutex.Lock()
	defer v.mutex.Unlock()

	now := v.now()
	for seen, expires := range v.seen {
		if now.After(expires) {
			delete(v.seen, seen)
		}
	}
	if _, ok := v.seen[given]; ok {
		return ErrReplay
	}
	v.seen[given] = signedAt.Add(v.tolerance)
	return nil
}

// inboundID is the shape of a BunMail id: a short prefix, an underscore and
// letters or digits. The id later becomes part of a request path to BunMail,
// so anything else (slashes, dots, spaces) is refused here.
var inboundID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// validInboundID reports whether id is safe to hand to the service.
func validInboundID(id string) bool {
	return inboundID.MatchString(id)
}
