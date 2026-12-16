package errclass

import "fmt"

// RequestFailedError is returned when an asynchronous request (polled through
// the /requests/{id}/status endpoint) ends with status FAILED.
//
// Its Error text matches what the generated WaitForRequest functions return
// today ("Request <id> failed: <message>"), so switching them to this type does
// not change any logged or matched error strings.
type RequestFailedError struct {
	// RequestID is the ID of the failed request.
	RequestID string
	// Message is metadata.message from the request status.
	Message string
	// Codes are the error codes found in Message, e.g. ["VDC-5-601"].
	Codes []string
}

// NewRequestFailedError builds a RequestFailedError, parsing error codes out of
// message.
func NewRequestFailedError(requestID, message string) *RequestFailedError {
	return &RequestFailedError{
		RequestID: requestID,
		Message:   message,
		Codes:     ParseCodes(message),
	}
}

// Error implements error.
func (e *RequestFailedError) Error() string {
	id, msg := e.RequestID, e.Message
	if id == "" {
		id = "<none>"
	}
	if msg == "" {
		msg = "<none>"
	}
	return fmt.Sprintf("Request %s failed: %s", id, msg)
}

// Code returns the first error code in the message, or "" if there is none.
func (e *RequestFailedError) Code() string {
	if len(e.Codes) == 0 {
		return ""
	}
	return e.Codes[0]
}
