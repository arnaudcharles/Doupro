package web

import "testing"

func TestVersionDisplayUsesSourceTagInsteadOfUnresolved(t *testing.T) {
	label, exact, digest := versionDisplay(
		"tiredofit/freescout:latest",
		"sha256:07734b3730a6858009ccbc03f71bb6655747a64001c67e888ad19efd051afad9",
	)
	if label != "latest" || exact || digest != "sha256:07734b3730a6…" {
		t.Fatalf("label=%q exact=%v digest=%q", label, exact, digest)
	}
}

func TestVersionDisplayPrefersExactVersion(t *testing.T) {
	label, exact, digest := versionDisplay("tiredofit/freescout:latest", "1.17.999")
	if label != "1.17.999" || !exact || digest != "" {
		t.Fatalf("label=%q exact=%v digest=%q", label, exact, digest)
	}
}

func TestSnapshotPairing(t *testing.T) {
	cases := []struct {
		name, app, running, previous, want string
	}{
		{"app runs the snapshot's image", "sha256:old", "sha256:old", "sha256:new", "current"},
		{"rollback switches back to it", "sha256:old", "sha256:new", "sha256:old", "rollback"},
		{"neither", "sha256:old", "sha256:newer", "sha256:new", "other"},
		{"running image unknown", "sha256:old", "", "sha256:old", "rollback"},
		{"no recorded pairing", "", "", "", "other"},
	}
	for _, tc := range cases {
		if got := snapshotPairing(tc.app, tc.running, tc.previous); got != tc.want {
			t.Errorf("%s: snapshotPairing = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestHumanBytes(t *testing.T) {
	for n, want := range map[int64]string{0: "0 B", 1023: "1023 B", 1024: "1.0 KiB", 5 << 20: "5.0 MiB", 3 << 30: "3.0 GiB"} {
		if got := humanBytes(n); got != want {
			t.Errorf("humanBytes(%d) = %q, want %q", n, got, want)
		}
	}
}
