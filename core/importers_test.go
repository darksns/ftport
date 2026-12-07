package core

import "testing"

func TestFzRemoteDir(t *testing.T) {
	cases := map[string]string{
		"1 0 4 home 3 www":            "/home/www",
		"1 0 11 public_html":          "/public_html",
		"1 0 6 my dir 3 www":          "/my dir/www",
		"":                            "",
		"1 0":                         "/",
	}
	for in, want := range cases {
		if got := fzRemoteDir(in); got != want {
			t.Errorf("%q: got %q want %q", in, got, want)
		}
	}
}
