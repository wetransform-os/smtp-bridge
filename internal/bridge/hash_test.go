package bridge

import "testing"

func TestFingerprint(t *testing.T) {
	if got := Fingerprint("lm_abc"); len(got) != 8 {
		t.Fatalf("len %d", len(got))
	}
	first, again, other := Fingerprint("lm_abc"), Fingerprint("lm_abc"), Fingerprint("lm_abd")
	if first != again || first == other {
		t.Fatal("not a stable distinct hash")
	}
}

func TestHashMessage(t *testing.T) {
	base := HashMessage("a@example.org", []string{"x@example.org", "y@example.org"}, []byte("body"))
	// recipient order does not matter
	if base != HashMessage("a@example.org", []string{"y@example.org", "x@example.org"}, []byte("body")) {
		t.Fatal("order")
	}
	// any change gives a new hash; field boundaries are unambiguous
	for _, other := range [][32]byte{
		HashMessage("b@example.org", []string{"x@example.org", "y@example.org"}, []byte("body")),
		HashMessage("a@example.org", []string{"x@example.org"}, []byte("body")),
		HashMessage("a@example.org", []string{"x@example.org", "y@example.org"}, []byte("bodY")),
		HashMessage("a@example.orgx@example.org", []string{"y@example.org"}, []byte("body")),
	} {
		if other == base {
			t.Fatal("collision")
		}
	}
}

func TestHashMessageDoesNotMutateRecipients(t *testing.T) {
	rcpts := []string{"y@example.org", "x@example.org"}
	HashMessage("a@example.org", rcpts, []byte("body"))
	if rcpts[0] != "y@example.org" {
		t.Fatal("input slice reordered")
	}
}
