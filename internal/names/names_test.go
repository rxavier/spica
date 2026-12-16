package names

import "testing"

func TestNameKey(t *testing.T) {
	cases := map[string]string{
		"L’Impératrice":    "l'imperatrice",
		"L'Impératrice":    "l'imperatrice",
		"l’imperatrice":    "l'imperatrice",
		"blink‐182":        "blink-182",
		"  The   Beatles ": "the beatles",
	}
	for in, want := range cases {
		if got := NameKey(in); got != want {
			t.Errorf("NameKey(%q)=%q want %q", in, got, want)
		}
	}
	// Combining marks are stripped, so accented letters compare by base letter.
	if NameKey("Café") != NameKey("Cafe") {
		t.Fatalf("%q != %q", NameKey("Café"), NameKey("Cafe"))
	}
}

func TestNormAndLoose(t *testing.T) {
	if Norm("Jane’s Addiction") != "janesaddiction" {
		t.Fatal(Norm("Jane’s Addiction"))
	}
	if NormLoose("Fikołek") != "fikolek" {
		t.Fatal(NormLoose("Fikołek"))
	}
	if NormLoose("Æther") != "aether" {
		t.Fatal(NormLoose("Æther"))
	}
}

func TestWildcardMatch(t *testing.T) {
	if !WildcardMatch("Fiko*ek", "Fikołek") {
		t.Fatal("expected mangled title to match")
	}
	if WildcardMatch("Fiko*ek", "Fikolec") {
		t.Fatal("must not match different length")
	}
	if !WildcardMatch("Jane*s", "Jane's") {
		t.Fatal("Icecast replaces punctuation with *")
	}
	if WildcardMatch("abc", "abd") {
		t.Fatal("letters must match")
	}
}

func TestSeedKeyStable(t *testing.T) {
	a := SeedKey(42, "track-1")
	b := SeedKey(42, "track-1")
	if string(a) != string(b) || len(a) != 8 {
		t.Fatalf("unstable seed key")
	}
	if string(a) == string(SeedKey(42, "track-2")) {
		t.Fatal("different keys collided")
	}
}
