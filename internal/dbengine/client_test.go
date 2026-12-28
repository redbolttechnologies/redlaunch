package dbengine

import "testing"

func TestStripDumpRestrictionEnvelope(t *testing.T) {
	for _, test := range []struct{ input, want string }{
		{"-- header\n\\restrict abc123\nCOPY x FROM stdin;\n\\restrict data\n\\.\n\\unrestrict abc123\n-- footer\n", "-- header\n\nCOPY x FROM stdin;\n\\restrict data\n\\.\n\n-- footer\n"},
		{"\\restrict abc\nSELECT 1;\n\\unrestrict xyz", "\\restrict abc\nSELECT 1;\n\\unrestrict xyz"},
		{"SELECT 1;\n\\restrict abc\n\\unrestrict abc", "SELECT 1;\n\\restrict abc\n\\unrestrict abc"},
		{"\\restrict abc\nSELECT 1;\n\\unrestrict abc\n\\! true", "\\restrict abc\nSELECT 1;\n\\unrestrict abc\n\\! true"},
		{"-- header\r\n\\restrict abc\r\nSELECT 1;\r\n\\unrestrict abc\r\n", "-- header\r\n\nSELECT 1;\r\n\n"},
	} {
		if got := string(stripDumpRestrictionEnvelope([]byte(test.input))); got != test.want {
			t.Fatalf("envelope handling: got %q, want %q", got, test.want)
		}
	}
}
