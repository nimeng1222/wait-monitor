package generic

import "testing"

func TestInitRequiresHTTPSProviderURLs(t *testing.T) {
	base := Addition{
		AuthURL:     "https://provider.example/authorize",
		TokenURL:    "https://provider.example/token",
		UserInfoURL: "https://provider.example/userinfo",
	}
	for name, mutate := range map[string]func(*Addition){
		"auth":     func(a *Addition) { a.AuthURL = "http://provider.example/authorize" },
		"token":    func(a *Addition) { a.TokenURL = "http://provider.example/token" },
		"userinfo": func(a *Addition) { a.UserInfoURL = "http://provider.example/userinfo" },
	} {
		t.Run(name, func(t *testing.T) {
			addition := base
			mutate(&addition)
			if err := (&Generic{Addition: addition}).Init(); err == nil {
				t.Fatal("expected plaintext OAuth URL to be rejected")
			}
		})
	}
}
