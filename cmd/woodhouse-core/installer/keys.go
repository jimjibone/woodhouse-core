package installer

import (
	_ "embed"
	"fmt"

	"github.com/woodhouseio/woodhouse-sign/sign"
)

//go:embed catalogue.pub
var officialKey []byte

// LoadTrustedKeys returns the official catalogue key followed by the keys in
// the given files.
func LoadTrustedKeys(extra []string) ([]*sign.PublicKey, error) {
	official, err := sign.ParsePublicKey(officialKey)
	if err != nil {
		return nil, fmt.Errorf("official catalogue key: %w", err)
	}
	keys := []*sign.PublicKey{official}
	for _, path := range extra {
		key, err := sign.LoadPublicKey(path)
		if err != nil {
			return nil, fmt.Errorf("trusted key %s: %w", path, err)
		}
		keys = append(keys, key)
	}
	return keys, nil
}
