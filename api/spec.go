package apidocs

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"
)

//go:embed openapi.yaml
var YAML []byte

func Document(mountPath string) (map[string]any, error) {
	var doc map[string]any
	if err := yaml.Unmarshal(YAML, &doc); err != nil {
		return nil, fmt.Errorf("parse OpenAPI: %w", err)
	}
	doc["servers"] = []any{map[string]any{"url": strings.TrimSuffix(mountPath, "/") + "/api/v1"}}
	return doc, nil
}

func JSON(mountPath string) ([]byte, error) {
	doc, err := Document(mountPath)
	if err != nil {
		return nil, err
	}
	return json.Marshal(doc)
}
