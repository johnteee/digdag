package config

import "testing"

func TestClientEndpointBoundaries(t *testing.T) {
	for raw, want := range map[string]string{
		"127.0.0.1:1234":           "http://127.0.0.1:1234",
		"http://[::1]/":            "http://[::1]:80",
		"https://API.Example/":     "https://api.example:443",
		"https://10.0.0.1:08443":   "https://10.0.0.1:8443",
		"https://[fd00::1]:9443":   "https://[fd00::1]:9443",
		"https://localhost":        "https://localhost:443",
		"https://203.0.113.1":      "",
		"https://169.254.169.254":  "",
		"https://[fe80::1%25eth0]": "",
		"https://localhost:":       "",
		"https://localhost:0":      "",
		"https://localhost:65536":  "",
		"https://bad_host.example": "",
		"https://api.example/path": "",
		"https://api.example?":     "",
		"https://api.example#":     "",
		"https://u:p@api.example":  "",
		"https://127.1":            "",
		"http://localhost":         "",
		"api.example:443":          "",
		"http://10.0.0.1":          "",
	} {
		got, err := clientOrigin(raw)
		if got != want || (err == nil) != (want != "") {
			t.Errorf("%s: got %q, %v; want %q", raw, got, err, want)
		}
	}
}
