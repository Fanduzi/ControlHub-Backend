// Package model provides domain entities for the resource management system.
package model

// curatedAvatarKeys is the closed allowlist of 40 VisualSkills IP-as-Logo
// operator avatar keys bundled with ControlHub Console.
var curatedAvatarKeys = []string{
	"corgi", "shiba", "cat", "tabby-cat", "calico-cat", "tuxedo-cat", "black-cat", "orange-cat",
	"siamese-cat", "ragdoll-cat", "maine-coon", "koala", "panda", "penguin", "owl", "frog",
	"whale", "capybara", "red-panda", "raccoon", "fox", "rabbit", "hedgehog", "otter",
	"seal", "turtle", "axolotl", "alpaca", "quokka", "narwhal", "flamingo", "bumblebee",
	"crocodile", "tiger", "squirrel", "elephant", "giraffe", "sloth", "octopus", "pufferfish",
}

var curatedAvatarKeySet = func() map[string]struct{} {
	set := make(map[string]struct{}, len(curatedAvatarKeys))
	for _, k := range curatedAvatarKeys {
		set[k] = struct{}{}
	}
	return set
}()

// AllowedAvatarKeys returns a fresh slice containing the 40 curated operator
// avatar keys in canonical display order.
func AllowedAvatarKeys() []string {
	out := make([]string, len(curatedAvatarKeys))
	copy(out, curatedAvatarKeys)
	return out
}

// IsValidAvatarKey reports whether key is either the empty string (initials
// fallback) or one of the 40 curated allowlisted avatar keys.
func IsValidAvatarKey(key string) bool {
	if key == "" {
		return true
	}
	_, ok := curatedAvatarKeySet[key]
	return ok
}
