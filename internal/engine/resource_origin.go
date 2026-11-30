package engine

import (
	"encoding/json"
	"errors"
	"strings"
)

type ResourceOrigin struct {
	Key    string `json:"key"`
	Scope  string `json:"scope"`
	Node   string `json:"node"`
	Path   string `json:"path"`
	Name   string `json:"name"`
	Digest string `json:"digest"`
}

func resourceOriginFields(v *ResourceOrigin) (string, string, error) {
	if v == nil {
		return "", "", nil
	}
	if len(v.Key) != 64 || !strings.HasPrefix(v.Digest, "sha256:") || len(v.Digest) != 71 {
		return "", "", errors.New("invalid resource origin")
	}
	b, e := json.Marshal(v)
	return v.Key, string(b), e
}
func decodeResourceOrigin(raw string) *ResourceOrigin {
	if raw == "" {
		return nil
	}
	var v ResourceOrigin
	if json.Unmarshal([]byte(raw), &v) != nil {
		return nil
	}
	return &v
}
