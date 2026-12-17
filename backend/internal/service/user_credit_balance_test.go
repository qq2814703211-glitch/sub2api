//go:build unit

package service

import "testing"

func TestUserAvailableBalance(t *testing.T) {
	finite := &User{CreditEnabled: true, CreditLimit: 100}
	if got := finite.AvailableBalance(30); got != 130 {
		t.Fatalf("finite credit: got %v want 130", got)
	}
	if got := finite.AvailableBalance(-100); got != 0 {
		t.Fatalf("finite credit at limit: got %v want 0", got)
	}
	if got := (&User{}).AvailableBalance(30); got != 30 {
		t.Fatalf("non-credit: got %v want 30", got)
	}
	if got := (&User{CreditEnabled: false, CreditLimit: 100}).AvailableBalance(30); got != 30 {
		t.Fatalf("disabled credit: got %v want 30", got)
	}
	if got := (&User{CreditEnabled: true, CreditLimit: 0}).AvailableBalance(-500); got <= 1e300 {
		t.Fatalf("unlimited credit should not be capped by raw balance, got %v", got)
	}
}
