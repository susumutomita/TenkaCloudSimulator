package catalog

import "net/http"

// Some JSON services also offer the Smithy RPC v2 CBOR protocol, and the SDK of
// a language chooses one. The simulator reads only JSON. A CBOR request has no
// X-Amz-Target, so without this file it would look like an Amazon S3 request.
// https://smithy.io/2.0/additional-specs/protocols/smithy-rpc-v2.html

// cborBinding is the JSON service that a CBOR request is for.
func (e *Engine) cborBinding(r *http.Request) *binding {
	if r.Header.Get("Smithy-Protocol") != "rpc-v2-cbor" || r.Header.Get("X-Amz-Target") != "" {
		return nil
	}
	service := restService(r)
	for _, b := range e.bindings {
		if b.model.Metadata.Protocol == "json" && b.signingName() == service {
			return b
		}
	}
	return nil
}

// refuseCBOR answers a CBOR request with an error that a CBOR client can read.
func (e *Engine) refuseCBOR(w http.ResponseWriter, r *http.Request) bool {
	b := e.cborBinding(r)
	if b == nil {
		return false
	}
	code, message := "UnknownOperationException", "The simulator reads "+b.spec.Title+" requests only in the AWS JSON protocol."
	NoteError(w, code, message)
	body := []byte{0xa2} // A map of two members.
	for _, text := range []string{"__type", code, "message", message} {
		body = append(append(body, 0x78, byte(len(text))), text...) // A text of up to 255 bytes.
	}
	w.Header().Set("Smithy-Protocol", "rpc-v2-cbor")
	w.Header().Set("Content-Type", "application/cbor")
	w.WriteHeader(http.StatusNotImplemented)
	_, _ = w.Write(body)
	return true
}
