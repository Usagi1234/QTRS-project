package intel

import "testing"

func TestEventAdvisoryKeyStableAndAvoidsTestdb(t *testing.T) {
	a := EventAdvisoryKey("v1:sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	b := EventAdvisoryKey("v1:sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	c := EventAdvisoryKey("v1:sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	if a != b {
		t.Fatalf("unstable key: %d vs %d", a, b)
	}
	if a == c {
		t.Fatal("different event_ids must not share lock key")
	}
	if a == reservedTestdbAdvisoryLockKey || c == reservedTestdbAdvisoryLockKey {
		t.Fatal("event lock collided with testdb advisory key")
	}
	if a <= 0 || c <= 0 {
		t.Fatalf("keys must be positive: %d %d", a, c)
	}
}

func TestUniqueSortedEventIDs(t *testing.T) {
	got := UniqueSortedEventIDs([]string{"b", "a", "b", " ", "a", "c"})
	want := []string{"a", "b", "c"}
	if len(got) != len(want) {
		t.Fatalf("got=%v want=%v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got=%v want=%v", got, want)
		}
	}
}
