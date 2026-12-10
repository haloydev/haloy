package api

import (
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
)

func encodeJSON(w http.ResponseWriter, status int, data any) error {
	w.Header().Set("Content-Type", "application/json")

	w.WriteHeader(status)

	return json.NewEncoder(w).Encode(data)
}

// decodeJSON reads a single JSON-encoded value from an io.Reader and decodes it
// strictly (rejecting unknown fields, duplicate keys, and trailing tokens).
func decodeJSON(r io.Reader, v any) error {
	err := jsonv2.UnmarshalRead(r, v, jsonv2.RejectUnknownMembers(true))
	if err == nil {
		return nil
	}

	if maxBytesErr, ok := errors.AsType[*http.MaxBytesError](err); ok {
		return maxBytesErr
	}
	if errors.Is(err, io.EOF) {
		return errors.New("request body must not be empty")
	}
	if synErr, ok := errors.AsType[*jsontext.SyntacticError](err); ok {
		if errors.Is(synErr.Err, io.ErrUnexpectedEOF) {
			if synErr.ByteOffset == 0 {
				return errors.New("request body must not be empty")
			}
			return fmt.Errorf("request body contains badly-formed JSON: %w", io.ErrUnexpectedEOF)
		}
		return errors.New("request body contains badly-formed JSON")
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return fmt.Errorf("request body contains badly-formed JSON: %w", io.ErrUnexpectedEOF)
	}
	if serr, ok := errors.AsType[*jsonv2.SemanticError](err); ok {
		if errors.Is(serr.Err, jsonv2.ErrUnknownName) {
			return fmt.Errorf("request body contains unknown field %q", serr.JSONPointer.LastToken())
		}
		if field := serr.JSONPointer.LastToken(); field != "" {
			return fmt.Errorf("request body contains an invalid value for the '%s' field", field)
		}
	}

	return err
}
