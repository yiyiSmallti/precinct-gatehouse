package subscription

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"time"
)

const ReviewPrefix = "ghreview1."

var loginPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

func reviewKey() ed25519.PublicKey {
	raw, err := base64.StdEncoding.DecodeString(os.Getenv("GATEHOUSE_REVIEW_PUBLIC_KEY"))
	if err != nil || len(raw) != ed25519.PublicKeySize {
		return nil
	}
	return raw
}
func ReviewReady() bool { return reviewKey() != nil }

// VerifyReview authenticates the dedicated review service, never an ordinary
// workspace grant. The signed subject is the Gitea owner of the particular PR.
func VerifyReview(token string) string {
	return verifyReview(token, "gatehouse/codex-review")
}

// ReviewCatalog identifies the host's discovery request. This proof cannot
// authorize inference and is never passed to a review worker.
func ReviewCatalog(token string) bool {
	return verifyReview(token, "gatehouse/review-catalog") == "catalog"
}

func verifyReview(token, audience string) string {
	if !strings.HasPrefix(token, ReviewPrefix) || len(token) > 1024 {
		return ""
	}
	msg, sig, ok := strings.Cut(token[len(ReviewPrefix):], ".")
	pub := reviewKey()
	if !ok || pub == nil {
		return ""
	}
	signature, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil || !ed25519.Verify(pub, []byte(ReviewPrefix+msg), signature) {
		return ""
	}
	body, err := base64.RawURLEncoding.DecodeString(msg)
	var claim struct {
		Login, Audience string
		Expires         int64
	}
	if err != nil || json.Unmarshal(body, &claim) != nil || claim.Audience != audience || !loginPattern.MatchString(claim.Login) {
		return ""
	}
	if ttl := claim.Expires - time.Now().Unix(); ttl <= 0 || ttl > 1800 {
		return ""
	}
	return claim.Login
}
