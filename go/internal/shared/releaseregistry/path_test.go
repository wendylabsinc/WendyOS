package releaseregistry

import "testing"

func TestArtifactPath(t *testing.T) {
	const origin = "https://storage.googleapis.com/wendyos-images-public"
	cases := map[string]string{
		origin + "/images/0.23.0/os.wendy":                                            "images/0.23.0/os.wendy",
		origin + "/pr/392/images/pr-392/os.wendy":                                     "pr/392/images/pr-392/os.wendy",
		origin + "/images/0.23.0/os.wendy?generation=17":                              "images/0.23.0/os.wendy",
		"http://storage.googleapis.com/wendyos-images-public/images/0.23.0/os.wendy":  "images/0.23.0/os.wendy",
		"https://STORAGE.googleapis.com/wendyos-images-public/images/0.23.0/os.wendy": "images/0.23.0/os.wendy",
		origin + "/images/0.23.0/os%2Dimage.wendy":                                    "images/0.23.0/os-image.wendy",
		"https://wendyos-images-public.storage.googleapis.com/images/0.23.0/os.wendy": "images/0.23.0/os.wendy",
		// Not the registry.
		"http://192.168.1.5:8000/os.wendy":                                          "",
		"https://storage.googleapis.com/other-bucket/images/os.wendy":               "",
		"https://storage.googleapis.com/wendyos-images-public-evil/images/os.wendy": "",
		"https://evil.example/wendyos-images-public/images/os.wendy":                "",
		origin:       "",
		origin + "/": "",
		"not a url":  "",
		"":           "",
	}
	for raw, want := range cases {
		if got := ArtifactPath(origin, raw); got != want {
			t.Errorf("ArtifactPath(%q) = %q, want %q", raw, got, want)
		}
	}
}
