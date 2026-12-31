package Security

import "errors"

// ErrTxRejected matches (with errors.Is) every error that refuses a
// transaction for its own content: a malformed or unsigned transaction, a hash
// or signature that does not match, the wrong chain, an unknown sender, too
// little balance, a nonce below the account's, or a submission rule. It is
// what a client may send by mistake (or on purpose); it is not a fault of this
// node.
//
// Node faults (a store or cache read that failed, a missing configuration)
// never match it, so callers can log a rejection as an ordinary event and keep
// a fault at ERROR. The error text a client sees is unchanged: a rejection
// wraps the original error and returns its text.
var ErrTxRejected = errors.New("transaction rejected")

// RejectionError is a transaction refused for its own content. Reason is a
// short machine-readable label for logs and metrics (for example
// "nonce_too_low" or "signature"); Err is the original error, whose text is
// what Error returns.
type RejectionError struct {
	Reason string
	Err    error
}

// Error returns the wrapped error's text unchanged.
func (e *RejectionError) Error() string {
	if e == nil || e.Err == nil {
		return ErrTxRejected.Error()
	}
	return e.Err.Error()
}

// Unwrap returns the original error, so errors.Is/As still see it.
func (e *RejectionError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// Is reports a match with ErrTxRejected.
func (e *RejectionError) Is(target error) bool {
	return target == ErrTxRejected
}

// NewRejection marks err as a rejection of the transaction's own content with
// the given reason. A nil err stays nil.
func NewRejection(reason string, err error) error {
	if err == nil {
		return nil
	}
	return &RejectionError{Reason: reason, Err: err}
}

// RejectionReason returns the reason of the first RejectionError in err's
// chain, and whether there is one.
func RejectionReason(err error) (string, bool) {
	var re *RejectionError
	if errors.As(err, &re) {
		return re.Reason, true
	}
	return "", false
}

// Rejection reasons used by this package and by the submission path.
const (
	RejectMalformed        = "malformed"
	RejectInvalidValue     = "invalid_value"
	RejectChainID          = "chain_id"
	RejectTxHash           = "tx_hash"
	RejectSignature        = "signature"
	RejectUnknownAccount   = "unknown_account"
	RejectInsufficientFund = "insufficient_funds"
	RejectNonceTooLow      = "nonce_too_low"
	RejectSubmissionPolicy = "submission_policy"
	RejectNewRecipientGas  = "new_recipient_gas"
	RejectGasRules         = "gas_rules"
)
