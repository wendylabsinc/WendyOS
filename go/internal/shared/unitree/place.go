package unitree

import (
	"slices"
	"strings"
)

// The same vocabulary constrains visual inference, stored labels and named navigation.
var placeLabels = []string{
	"bathroom", "bedroom", "dining room", "garage", "garden", "hallway",
	"kitchen", "laundry room", "living room", "office",
}

func RecognizedPlaceLabels() []string { return slices.Clone(placeLabels) }

func CanonicalPlaceLabel(label string) string {
	label = strings.Join(strings.Fields(strings.ToLower(label)), " ")
	if slices.Contains(placeLabels, label) {
		return label
	}
	return ""
}
