package intel

import (
	"testing"

	"qtrs/internal/config"
)

func TestAuthenticateBearer(t *testing.T) {
	auth := NewAuthenticator([]config.AgentCredential{
		{AgentID: "prod-1", Role: "chief_analyst", Token: "secret-prod"},
		{AgentID: "rev-1", Role: "reviewer", Token: "secret-rev"},
	})
	id, ok := auth.AuthenticateBearer("Bearer secret-prod")
	if !ok || id.AgentID != "prod-1" || id.Role != "chief_analyst" {
		t.Fatalf("got %+v ok=%v", id, ok)
	}
	if _, ok := auth.AuthenticateBearer("Bearer wrong"); ok {
		t.Fatal("expected invalid token rejection")
	}
	if _, ok := auth.AuthenticateBearer(""); ok {
		t.Fatal("expected missing header rejection")
	}
	if _, ok := auth.AuthenticateBearer("Basic secret-prod"); ok {
		t.Fatal("expected non-bearer rejection")
	}
}

func TestRoleGates(t *testing.T) {
	if !CanIngestReports("chief_analyst") {
		t.Fatal("producer should ingest")
	}
	if CanReview("chief_analyst") {
		t.Fatal("producer must not review")
	}
	if !CanReview("reviewer") {
		t.Fatal("reviewer should review")
	}
}
