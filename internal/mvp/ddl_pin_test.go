package mvp

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"strings"
	"testing"
)

// The recording DDL is pinned by BYTES, and the pin moved with the asset.
//
// The installer refuses any byte that is not the pinned draft, so the pin
// cannot be preserved by a comment: the BTCUSDT bytes were archived as their
// own file and the constant now names the active-asset draft. This test holds
// both ends of that move, so neither the live pin nor the archived history can
// drift unnoticed.
const (
	activeDraftPath   = "../../migrations/drafts/0005_demo_mvp_draft.sql"
	archivedDraftPath = "../../migrations/archive/0005_demo_mvp_draft_btc_47e2b218.sql"
	archivedDraftHash = "47e2b21837104647f61a39eebf14a4ee69bd7088a4f2afc8d6f422659ea85fdd"
)

func sha256File(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func TestTheInstallerPinMatchesTheDraftOnDisk(t *testing.T) {
	if got := sha256File(t, activeDraftPath); got != trialDDLHash {
		t.Fatalf("the 0005 draft hashes to %s but the installer pin is %s; the installer refuses any byte "+
			"change, so the constant and the file move in the same change", got, trialDDLHash)
	}
}

func TestTheArchivedBTCDraftIsPreservedUnchanged(t *testing.T) {
	if got := sha256File(t, archivedDraftPath); got != archivedDraftHash {
		t.Fatalf("the archived BTCUSDT draft hashes to %s, want %s: an archived file is history and is "+
			"never edited", got, archivedDraftHash)
	}
	raw, e := os.ReadFile(archivedDraftPath)
	if e != nil {
		t.Fatal(e)
	}
	for _, bad := range [][]byte{raw, []byte("ALTER TABLE demo_sessions ADD COLUMN bad TEXT;")} {
		if _, e := trialDDL(bad); e == nil {
			t.Fatal("installer accepted unapproved SQL")
		}
	}
	if trialDDLHash == archivedDraftHash {
		t.Fatal("the live pin and the archived pin must differ; otherwise the asset change never happened")
	}
}

// The DDL creates its own demo_ objects and nothing else. The installer walks
// the statements it is handed, so a statement that touched another namespace
// would be executed inside the same owned transaction.
func TestThePinnedDDLCreatesOnlyDemoObjects(t *testing.T) {
	raw, err := os.ReadFile(activeDraftPath)
	if err != nil {
		t.Fatalf("read the draft: %v", err)
	}
	ops, err := trialDDL(raw)
	if err != nil {
		t.Fatalf("the pinned draft must parse: %v", err)
	}
	if len(ops) != 24 {
		t.Fatalf("the pinned draft must hold exactly 24 statements, got %d", len(ops))
	}
	tables, indexes, episodes := 0, 0, 0
	for _, op := range ops {
		switch {
		case strings.HasPrefix(op, "CREATE TABLE IF NOT EXISTS demo_"):
			tables++
		case strings.HasPrefix(op, "CREATE INDEX IF NOT EXISTS demo_"):
			indexes++
		default:
			t.Fatalf("a statement outside the demo_ namespace reached the installer: %s", op)
		}
		if strings.Contains(op, "demo_position_episodes") {
			episodes++
		}
	}
	if tables != 13 || indexes != 11 {
		t.Fatalf("want 13 tables and 11 indexes, got %d and %d", tables, indexes)
	}
	if episodes < 2 {
		t.Fatalf("the episode table and its index are what the holding clock is restored from, found %d "+
			"statements mentioning it", episodes)
	}
	// A single extra byte is a different file and must not install.
	if _, err := trialDDL(append(raw, '\n')); err == nil {
		t.Fatal("an unpinned byte sequence must never install")
	}
}
