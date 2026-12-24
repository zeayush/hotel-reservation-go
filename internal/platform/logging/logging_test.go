package logging

import "testing"

func TestMasking(t *testing.T) {
	t.Parallel()
	tests := []struct{ in, email, phone string }{
		{"", "", ""},
		{"guest@example.com", "g***@example.com", "guest**********om"},
		{"+919812345678", "***", "+9198******78"},
		{"short", "***", "***"},
	}
	for _, tt := range tests {
		if got := MaskEmail(tt.in); got != tt.email {
			t.Errorf("MaskEmail(%q) = %q, want %q", tt.in, got, tt.email)
		}
		if got := MaskPhone(tt.in); got != tt.phone {
			t.Errorf("MaskPhone(%q) = %q, want %q", tt.in, got, tt.phone)
		}
	}
}

func TestToken_Truncates(t *testing.T) {
	t.Parallel()
	if got := Token("0123456789abcdef").Value.String(); got != "01234567" {
		t.Errorf("got %q", got)
	}
	if got := Token("abc").Value.String(); got != "abc" {
		t.Errorf("got %q", got)
	}
}
