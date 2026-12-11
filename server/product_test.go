package server

import "testing"

func TestProductModeValue(t *testing.T) {
	cases := []struct {
		env  string
		want string
	}{
		{"", "code"},
		{"code", "code"},
		{"CODE", "code"},
		{"pentest", "pentest"},
		{"  PenTest  ", "pentest"},
		{"bogus", "code"},
	}
	for _, tc := range cases {
		t.Setenv("ANVIL_PRODUCT_MODE", tc.env)
		s := &Server{}
		if got := s.productModeValue(); got != tc.want {
			t.Fatalf("ANVIL_PRODUCT_MODE=%q: got %q, want %q", tc.env, got, tc.want)
		}
	}
}

func TestPentestBlocked(t *testing.T) {
	for _, tc := range []struct {
		env  string
		want bool
	}{
		{"", true},
		{"code", true},
		{"pentest", false},
		{"PENTEST", false},
		{"bogus", true},
	} {
		t.Setenv("ANVIL_PRODUCT_MODE", tc.env)
		s := &Server{}
		if got := s.pentestBlocked(); got != tc.want {
			t.Fatalf("ANVIL_PRODUCT_MODE=%q: pentestBlocked = %v, want %v", tc.env, got, tc.want)
		}
	}
}
