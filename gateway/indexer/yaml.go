package indexer

import "gopkg.in/yaml.v3"

// unmarshalYAML and marshalYAML exist so the registry's serialisation has one
// home. grepai writes this file too, so the encoding must stay ordinary YAML
// with two-space indentation rather than anything clever.
func unmarshalYAML(raw []byte, v any) error {
	return yaml.Unmarshal(raw, v)
}

func marshalYAML(v any) ([]byte, error) {
	return yaml.Marshal(v)
}
