package pipeline

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"net/http"
	"slices"
	"strings"

	"github.com/yiyiSmallti/precinct-gatehouse/internal/config"
	"github.com/yiyiSmallti/precinct-gatehouse/internal/oai"
	"github.com/yiyiSmallti/precinct-gatehouse/internal/policy"
	"github.com/yiyiSmallti/precinct-gatehouse/internal/subscription"
)

// A subscription is addressed explicitly. It never becomes a fallback for an
// organization group, and a device or workspace policy can still deny use.
func CanUsePlan(pc *policy.Context, owner, class string) bool {
	return canUseDevice(pc, class) && OrgPrincipalID(pc.Tenant, pc.User) == owner &&
		(pc.OnBehalfOf == "" || pc.OnBehalfOf == pc.User) && slices.Contains(pc.AllowedGroups, "external-strong")
}

func ReviewModel(cfg *config.Config, login string) (ref, owner string) {
	if login == "" || cfg.Mode != "org" {
		return "", ""
	}
	for _, p := range cfg.Providers {
		if p.Subscription != "" && p.ReviewLogin == login && len(p.Models) > 0 {
			if ref != "" {
				return "", ""
			}
			ref, owner = p.Name+"/"+p.Models[0], p.Owner
		}
	}
	return
}

func (p *Pipeline) handleReview(ctx context.Context, st *reqState, r *http.Request, tok string) error {
	login := subscription.VerifyReview(tok)
	if login == "" {
		return oai.Errorf(401, "invalid_review_identity", "invalid review identity")
	}
	ref, owner := ReviewModel(st.snap.Cfg, login)
	if ref == "" || st.protocol != "responses" || r.Header.Get(deviceHeader) != "" {
		return oai.Errorf(403, "review_not_allowed", "review subscription unavailable")
	}
	req, err := p.readRequest(st, r)
	if err != nil {
		return err
	}
	if oai.Str(req, "model") != ref {
		return oai.Errorf(403, "model_not_allowed", "review model not allowed")
	}
	class, err := requestClass(r, "internal")
	if err != nil {
		return err
	}
	if class == "confidential" {
		return oai.Errorf(403, "data_class_not_allowed", "review requires external model access")
	}
	st.reviewOwner = owner
	st.claims.ID = "review:" + login
	st.claims.Name = "codex-review"
	st.rec.TokenID, st.rec.TokenName = st.claims.ID, st.claims.Name
	st.rec.Source = "codex-review"
	st.rec.Tenant, _, _ = strings.Cut(strings.TrimPrefix(owner, "org:"), "/")
	st.rec.User = "codex-review"
	st.rec.OnBehalfOf = owner
	st.rec.DataClass = "internal"
	st.admitted = true
	mac := hmac.New(sha256.New, p.UserKey)
	mac.Write([]byte(st.claims.ID + "\x00" + owner))
	return p.serve(ctx, st, r, req, "internal", mac.Sum(nil), map[string]bool{ref: true})
}
