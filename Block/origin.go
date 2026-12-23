package Block

// TxOrigin identifies the transport and network peer of a SubmitRawTransaction
// caller, for logs and traces. It grants no privilege: every transaction,
// whoever sends it, must pass Security.AllChecks (the former unsigned
// same-host contract-creation bypass, audit SEC-02, is removed).
type TxOrigin struct {
	Transport  string // "http", "grpc"
	RemoteAddr string // peer host or host:port; "" when unknown
}

// OriginHTTP builds an origin from an HTTP caller's SOCKET peer address
// (request.RemoteAddr). Do NOT pass X-Forwarded-For / ClientIP here — those are
// client-spoofable (audit SEC-05).
func OriginHTTP(remoteAddr string) TxOrigin {
	return TxOrigin{Transport: "http", RemoteAddr: remoteAddr}
}

// OriginUntrusted is the origin for a caller with no socket peer in context
// (e.g. the public JSON-RPC facade).
func OriginUntrusted(transport string) TxOrigin {
	return TxOrigin{Transport: transport}
}
