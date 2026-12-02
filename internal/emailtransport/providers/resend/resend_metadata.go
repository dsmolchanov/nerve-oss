package resend

import (
	"errors"
	"io"
)

// Send receipts and attachment descriptors contain IDs or URLs, not message content.
const maxResendMetadataBytes = 64 << 10

var errResendMetadataTooLarge = errors.New("resend metadata exceeds bounded size")

func readResendMetadata(r io.Reader) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, maxResendMetadataBytes+1))
	if err != nil {
		return nil, errors.New("read resend metadata response")
	}
	if len(body) > maxResendMetadataBytes {
		return nil, errResendMetadataTooLarge
	}
	return body, nil
}
