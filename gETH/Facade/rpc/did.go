package rpc

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"gossipnode/gETH/Facade/Service/Types"
)

// maxDIDParamLen bounds the DID a caller may pass to jmdt_getDID. A did:jmdt
// DID is about 60 characters; the bound only keeps junk out of the query.
const maxDIDParamLen = 256

// parseDIDParam checks the jmdt_getDID param: a string that starts with
// "did:", at most maxDIDParamLen bytes, printable ASCII with no spaces. It does
// not check the method or the address: the lookup answers for any DID the node
// stores (did:jmdt and the legacy did:jmdn), and null for any other.
func parseDIDParam(v any) (string, error) {
	did, ok := v.(string)
	if !ok {
		return "", errors.New("DID must be a string")
	}
	if !strings.HasPrefix(did, "did:") {
		return "", errors.New(`DID must start with "did:"`)
	}
	if len(did) > maxDIDParamLen {
		return "", fmt.Errorf("DID is longer than %d bytes", maxDIDParamLen)
	}
	for i := 0; i < len(did); i++ {
		if c := did[i]; c <= ' ' || c > '~' {
			return "", errors.New("DID must be printable ASCII with no spaces")
		}
	}
	return did, nil
}

// didRecordJSON is the jmdt_getDID result.
type didRecordJSON struct {
	DID         string `json:"did"`
	Address     string `json:"address"`
	AccountType string `json:"accountType"`
	Created     string `json:"created,omitempty"`
	Updated     string `json:"updated,omitempty"`
	// Deactivated is left out when false, so an active DID's answer is the
	// same bytes as before registries were read.
	Deactivated bool `json:"deactivated,omitempty"`
}

// marshalDIDRecord renders a record for jmdt_getDID; nil (no account) renders
// as JSON null. Times are RFC 3339 UTC to the second, left out when not stored.
func marshalDIDRecord(rec *Types.DIDRecord) *didRecordJSON {
	if rec == nil {
		return nil
	}
	return &didRecordJSON{
		DID:         rec.DID,
		Address:     rec.Address,
		AccountType: rec.AccountType,
		Created:     didTimeString(rec.Created),
		Updated:     didTimeString(rec.Updated),
		Deactivated: rec.Deactivated,
	}
}

func didTimeString(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}
