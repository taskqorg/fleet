package contract

import "testing"

// Own test O1: a granted folder or a granted site policy admits nothing beyond what the owner wrote.
func TestGrantAdmitsOnlyWhatIsWritten(t *testing.T) {
	t.Run("server folder", func(t *testing.T) {
		granted := []string{"/home/revilio/revilio.com/web/uploads"}
		for _, c := range []struct {
			in, want string
			ok       bool
		}{
			{"/home/revilio/revilio.com/web/uploads/12/a.pdf", "/uploads/12/a.pdf", true},
			{"/home/revilio/revilio.com/web/uploads", "/uploads", true},
			{"/uploads/12", "/uploads/12", true},
			{"uploads/12", "/uploads/12", true},
			{"/", "/", true},
			{"/home/revilio/revilio.com/config/db.php", "", false},
			{"/uploads/../etc/passwd", "", false},
			{"/home/revilio/revilio.com/web/uploadsx/1", "", false},
			{"/uploads/12/scan..v2.pdf", "/uploads/12/scan..v2.pdf", true},
		} {
			got, err := ChrootPath(granted, c.in)
			if (err == nil) != c.ok || got != c.want {
				t.Errorf("%q: %q %v, want %q ok %v", c.in, got, err, c.want, c.ok)
			}
		}
	})
	t.Run("site policy", func(t *testing.T) {
		base := "https://api.example.test:443/prefix/"
		valid := ProjectHTTPConfig{BaseUrl: base, Auth: "bearer", Allow: []ProjectHTTPRule{
			{Method: "GET", Path: "/reports/**"}, {Method: "POST", Path: "/reports"},
		}}
		if err := valid.ValidatePolicy(); err != nil {
			t.Fatal(err)
		}
		for _, origin := range []string{
			"http://api.example.test", "https://", "https://user@api.example.test", "https://api.example.test?",
			"https://api.example.test/#", "https://api.example.test/a/../b", "https://api.example.test/a%2fb",
			"https://api.example.test//b", "https://api.example.test:65536", "https://api.example.test:",
		} {
			c := valid
			c.BaseUrl = origin
			if c.ValidatePolicy() == nil {
				t.Errorf("accepted origin %q", origin)
			}
		}
		for _, name := range []string{"Host", "X-Forwarded-Host", "X-HTTP-Method-Override", "Content-Type", "Idempotency-Key", "X-Bad\r\nInjected"} {
			c := valid
			c.Auth, c.Header = "header", &name
			if c.ValidatePolicy() == nil {
				t.Errorf("accepted header %q", name)
			}
		}
		for _, route := range []string{"/report**", "/reports/*", "/reports/**/id", "/reports/../**", "/reports/%2e%2e", "//reports", "https://api.example.test"} {
			c := valid
			c.Allow = []ProjectHTTPRule{{Method: "GET", Path: route}}
			if c.ValidatePolicy() == nil {
				t.Errorf("accepted path pattern %q", route)
			}
		}
		for _, test := range []struct {
			method, path string
			allowed      bool
		}{
			{"GET", "/reports/a/b", true}, {"GET", "/reports/", true}, {"GET", "/reports", false},
			{"GET", "/reports-old/x", false}, {"POST", "/reports", true}, {"POST", "/reports/a", false},
			{"HEAD", "/reports/a", false},
		} {
			if got := valid.Allows(test.method, test.path); got != test.allowed {
				t.Errorf("%s %s allowed = %t", test.method, test.path, got)
			}
		}
	})
}
