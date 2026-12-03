package muse

import (
	"encoding/json"
	"fmt"
)

// marshalBody renders a request body. A nil body becomes an empty body, a
// []byte is passed through, and anything else is JSON-encoded.
func marshalBody(body any) ([]byte, error) {
	switch v := body.(type) {
	case nil:
		return nil, nil
	case []byte:
		return v, nil
	case json.RawMessage:
		return v, nil
	default:
		raw, err := json.Marshal(v)
		if err != nil {
			return nil, fmt.Errorf("muse: marshal request body: %w", err)
		}
		return raw, nil
	}
}

func jsonUnmarshal(raw []byte, out any) error {
	return json.Unmarshal(raw, out)
}
