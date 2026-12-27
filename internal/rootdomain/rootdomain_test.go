package rootdomain

import "testing"

func TestCoversTheRootDomainAndNamesUnderItOnly(t *testing.T) {
	for host, want := range map[string]bool{
		"barn.example.com":                   true,
		"shop.barn.example.com":              true,
		"vite.feature.shop.barn.example.com": true,
		"example.com":                        false,
		"shopbarn.example.com":               false,
		"shop.localhost":                     false,
	} {
		if got := Covers("barn.example.com", host); got != want {
			t.Errorf("Covers(barn.example.com, %s) = %v, want %v", host, got, want)
		}
	}
}
