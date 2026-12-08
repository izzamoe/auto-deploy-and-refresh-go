package changelog

import "testing"

// Addendum 003-C (T136, FR-C04): `make changelog-check` refuses a release without an entry.

func TestCheck_ReleaseNeedsItsEntry(t *testing.T) {
	entries, err := Parse(validFile) // v1.19.0 TBD, v1.18.0 and v1.17.0 dated
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		stamp   string
		wantErr bool
		why     string
	}{
		{"v1.18.0", false, "a tag with a dated entry"},
		{"v1.17.0", false, "an older tag with a dated entry"},
		{"v1.20.0", true, "a tag with no entry at all"},
		{"v1.19.0", true, "a tag whose entry is still TBD"},
		{"v1.19.0-4-g0123abc", false, "commits after a tag whose entry is TBD: still in development"},
		{"v1.19.0-dirty", false, "a dirty tree is not the release"},
		{"v1.18.0-5-g0123abc-dirty", false, "a development build of a known version"},
		{"v1.21.0-2-g0123abc", true, "a development build of a version that has no entry"},
		{"dev", false, "an untagged build is not checked"},
		{"", false, "no stamp is not checked"},
		{"0123abc", false, "a bare commit is not checked"},
	}
	for _, tc := range cases {
		err := Check(entries, tc.stamp)
		if (err != nil) != tc.wantErr {
			t.Errorf("Check(%q) = %v, wantErr %v (%s)", tc.stamp, err, tc.wantErr, tc.why)
		}
	}
}
