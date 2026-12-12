package httpserver

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"

	"github.com/romangergovskiy/paycore/internal/platform/apperror"
	"github.com/romangergovskiy/paycore/internal/platform/idempotency"
)

var invalidMutationBody = apperror.New(apperror.KindInvalid, apperror.CodeInvalidRequest, "Request is invalid.")

// DecodeMutationBody validates a JSON object and returns its canonical wire representation.
func DecodeMutationBody[T any](r io.Reader, fields ...string) (T, []byte, error) {
	var body T
	decoder := json.NewDecoder(r)
	object, err := decodeAccountObject(decoder, fields)
	if err != nil {
		return body, nil, err
	}
	var extra json.RawMessage
	if err := decoder.Decode(&extra); err != io.EOF {
		return body, nil, accountBodyError(err)
	}
	if err := json.Unmarshal(object, &body); err != nil {
		return body, nil, invalidMutationBody
	}
	canonical, err := idempotency.CanonicalJSON(object)
	if err != nil {
		return body, nil, invalidMutationBody
	}
	return body, canonical, nil
}

func decodeAccountObject(decoder *json.Decoder, fields []string) (json.RawMessage, error) {
	var raw json.RawMessage
	if err := decoder.Decode(&raw); err != nil {
		return nil, accountBodyError(err)
	}

	object := json.NewDecoder(bytes.NewReader(raw))
	token, err := object.Token()
	if err != nil || token != json.Delim('{') {
		return nil, invalidMutationBody
	}
	// The typed decoder accepts aliases and uses the last occurrence. Reject
	// both so the canonical hash and the executed request agree.
	seen := make(map[string]bool, len(fields))
	for object.More() {
		token, err := object.Token()
		key, ok := token.(string)
		if err != nil || !ok || !slices.Contains(fields, key) || seen[key] {
			return nil, invalidMutationBody
		}
		seen[key] = true
		var value json.RawMessage
		if err := object.Decode(&value); err != nil {
			return nil, invalidMutationBody
		}
	}
	return raw, nil
}

func accountBodyError(err error) error {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return err
	}
	return invalidMutationBody
}
