package daemonconfig

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/codefresh-io/dind-cleaner/internal/config"
)

type gcRule struct {
	All          bool   `json:"all"`
	MinFreeSpace string `json:"minFreeSpace"`
	MaxUsedSpace string `json:"maxUsedSpace"`
}

type gcConfig struct {
	Enabled bool     `json:"enabled"`
	Policy  []gcRule `json:"policy"`
}

// Generate returns the daemon.json for dockerd to start with and the
// builder.gc section it added. The section is nil when the input has its own,
// which is then kept unchanged. dockerd matches the builder and gc keys case-insensitively, so
// the lookup does too. The reserve is added to minFreeSpace because BuildKit
// counts the root reserve as free space while the cleaner's thresholds are on
// the df basis.
func Generate(input []byte, thresholds config.DiskThresholds, totalBytes, reservedBytes int64) (output, gc []byte, err error) {
	top, err := decodeObject(input, "daemon.json")
	if err != nil {
		return nil, nil, err
	}

	builderKey := findKey(top, "builder")
	builder := map[string]json.RawMessage{}
	if builderKey != "" {
		if builder, err = decodeObject(top[builderKey], "builder"); err != nil {
			return nil, nil, err
		}
		if findKey(builder, "gc") != "" {
			return input, nil, nil
		}
	} else {
		builderKey = "builder"
	}

	gc, err = json.Marshal(gcConfig{
		Enabled: true,
		Policy: []gcRule{{
			All:          true,
			MinFreeSpace: strconv.FormatInt(thresholds.Space.Emergency/2+reservedBytes, 10),
			MaxUsedSpace: strconv.FormatInt(totalBytes, 10),
		}},
	})
	if err != nil {
		return nil, nil, err
	}
	builder["gc"] = gc

	top[builderKey], err = json.Marshal(builder)
	if err != nil {
		return nil, nil, err
	}
	output, err = json.Marshal(top)
	if err != nil {
		return nil, nil, err
	}
	return output, gc, nil
}

func decodeObject(data []byte, what string) (map[string]json.RawMessage, error) {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(data, &object); err != nil {
		return nil, fmt.Errorf("parse %s: %w", what, err)
	}
	if object == nil {
		return nil, fmt.Errorf("parse %s: not a JSON object", what)
	}
	return object, nil
}

func findKey(object map[string]json.RawMessage, name string) string {
	for key := range object {
		if strings.EqualFold(key, name) {
			return key
		}
	}
	return ""
}
