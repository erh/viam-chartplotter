package osmtiler

import "testing"

func TestIsProtectedAreaOverlay(t *testing.T) {
	cases := []struct {
		name string
		tags map[string]string
		want bool
	}{
		{"national seashore", map[string]string{"boundary": "protected_area", "leisure": "nature_reserve"}, true},
		{"national park boundary", map[string]string{"boundary": "national_park"}, true},
		{"marine protected area", map[string]string{"boundary": "marine_protected_area"}, true},
		// USVI relation 2910732: the park's water, tagged only this way.
		{"bare nature reserve", map[string]string{"leisure": "nature_reserve", "type": "multipolygon"}, true},
		{"park", map[string]string{"leisure": "park"}, false},
		{"forest", map[string]string{"natural": "wood"}, false},
		{"admin", map[string]string{"boundary": "administrative"}, false},
		{"no tags", nil, false},
	}
	for _, c := range cases {
		if got := isProtectedAreaOverlay(c.tags); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}
