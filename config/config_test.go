package config

import "testing"

func TestImagesOfAVersion(t *testing.T) {
	defer SetVersion("0.0.0")
	for v, want := range map[string][2]string{
		"0.8.0":                    {baseLatestImage, "latest"},
		"0.8.0-alpha.1":            {baseAlphaImage, "alpha"},
		"v0.8.0-rc.2":              {baseAlphaImage, "alpha"},
		"v0.8.0-alpha.1-3-gabc":    {baseDevImage, "latest"},
		"v0.7.8-61-g108f8ca-dirty": {baseDevImage, "latest"},
	} {
		if SetVersion(v); Defaults().SharedVM.Image != want[0] || ImageChannel() != want[1] {
			t.Errorf("%s: %s, %s", v, Defaults().SharedVM.Image, ImageChannel())
		}
	}
}
