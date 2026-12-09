package transactions

import (
	"encoding/base64"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
)

var cursorEncoding = base64.RawURLEncoding.Strict()

func (c Cursor) Encode() string {
	return cursorEncoding.EncodeToString([]byte(c.CreatedAt.UTC().Format(time.RFC3339Nano) + "/" + c.ID.String()))
}

func ParseCursor(text string) (*Cursor, error) {
	invalid := errors.New("invalid payment cursor")
	if len(text) == 0 || len(text) > 128 {
		return nil, invalid
	}
	raw, err := cursorEncoding.DecodeString(text)
	if err != nil {
		return nil, invalid
	}
	stamp, idText, ok := strings.Cut(string(raw), "/")
	when, timeErr := time.Parse(time.RFC3339Nano, stamp)
	id, idErr := uuid.Parse(idText)
	if !ok || timeErr != nil || idErr != nil || id == uuid.Nil {
		return nil, invalid
	}
	return &Cursor{CreatedAt: when, ID: id}, nil
}
