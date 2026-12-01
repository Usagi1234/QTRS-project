package intel

import (
	"crypto/subtle"
	"strings"

	"qtrs/internal/config"
)

// Authenticator resolves bearer tokens to server-configured identities.
type Authenticator struct {
	credentials []config.AgentCredential
}

// NewAuthenticator constructs an authenticator from config credentials.
func NewAuthenticator(creds []config.AgentCredential) *Authenticator {
	cp := make([]config.AgentCredential, len(creds))
	copy(cp, creds)
	return &Authenticator{credentials: cp}
}

// AuthenticateBearer validates Authorization: Bearer <token> with constant-time compare.
// Authorization is never derived from request body fields.
func (a *Authenticator) AuthenticateBearer(header string) (Identity, bool) {
	if a == nil || len(a.credentials) == 0 {
		return Identity{}, false
	}
	scheme, token, ok := strings.Cut(strings.TrimSpace(header), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return Identity{}, false
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return Identity{}, false
	}
	var matched *config.AgentCredential
	for i := range a.credentials {
		cand := a.credentials[i].Token
		if subtle.ConstantTimeCompare([]byte(cand), []byte(token)) == 1 {
			matched = &a.credentials[i]
			// continue scanning to keep compare work closer to constant across entries
		} else if len(cand) == len(token) {
			_ = subtle.ConstantTimeCompare([]byte(cand), []byte(token))
		}
	}
	if matched == nil {
		return Identity{}, false
	}
	return Identity{AgentID: matched.AgentID, Role: matched.Role}, true
}

// CanIngestReports reports whether the authenticated role may POST reports.
func CanIngestReports(role string) bool {
	switch role {
	case "chief_analyst", "researcher", "developer", "other", "reviewer":
		return true
	default:
		return false
	}
}

// CanReview reports whether the authenticated role may set verification/feature_ready.
func CanReview(role string) bool {
	return role == RoleReviewer
}
