package contract

import "testing"

// Requirement: an agent names files by the server's path or by the chroot's folder; nothing outside the granted
// folders is reachable.
func TestChrootPath(t *testing.T) {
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
}
