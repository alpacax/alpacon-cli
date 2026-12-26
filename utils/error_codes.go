package utils

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

const (
	ServiceTokenAccountNotOwn     = "service_token_account_not_own"
	ApplicationSystemUserNotFound = "application_system_user_not_found"

	// Validation codes the server may send with only the generic "Invalid input." message.
	ServerUsernameGroupnameInvalid = "server_username_groupname_invalid"
	WebFTPNameTooLong              = "webftp_name_too_long"
	WebFTPInvalidPath              = "webftp_invalid_path"
	WebFTPFileTooLarge             = "webftp_file_too_large"
	WebFTPMultipartIncomplete      = "webftp_multipart_incomplete"
	WebFTPStorageUnavailable       = "webftp_storage_unavailable"
)

// Synthetic error_code values: the CLI's own, for failures the server sent no code for.
const (
	ErrorCodeUsage                = "usage_error" // local validation that never reached the server
	ErrorCodeNotLoggedIn          = "not_logged_in"
	ErrorCodeConfirmationRequired = "confirmation_required"
	ErrorCodeNetwork              = "network_error"
	ErrorCodeNotApproved          = "not_approved"
	ErrorCodeMFARequired          = "mfa_required"
	ErrorCodeCLI                  = "cli_error"
	ErrorCodeCommandStillRunning  = "command_still_running"
	ErrorCodeRemoteCommandFailed  = "remote_command_failed" // a remote command ended in failure
	ErrorCodeLocalCommandFailed   = "local_command_failed"  // tunnel's local command exited non-zero
	ErrorCodePurposeRefused       = "purpose_refused"
)

// ErrNotLoggedIn marks a missing config file; a malformed or unreadable one stays cli_error.
var ErrNotLoggedIn = errors.New("not logged in")

type notLoggedInError struct{ err error }

func (e notLoggedInError) Error() string   { return e.err.Error() }
func (e notLoggedInError) Unwrap() []error { return []error{ErrNotLoggedIn, e.err} }

// MarkNotLoggedIn tags err with ErrNotLoggedIn and leaves its message as it was.
func MarkNotLoggedIn(err error) error {
	return notLoggedInError{err: err}
}

type usageError struct{ err error }

func (e usageError) Error() string       { return e.err.Error() }
func (e usageError) Unwrap() error       { return e.err }
func (e usageError) ErrorCode() string   { return ErrorCodeUsage }
func (e usageError) ErrorSource() string { return "" }

// MarkUsageError tags err as a command-line mistake, so ClassifyError reports usage_error for it.
func MarkUsageError(err error) error {
	if err == nil {
		return nil
	}
	return usageError{err: err}
}

// IsUsageError reports whether MarkUsageError tagged err or an error it wraps; a server's
// usage_error code does not count, since only this process knows its command line was wrong.
func IsUsageError(err error) bool {
	return errors.As(err, new(usageError))
}

func usageErrorIn(args []any) bool {
	return slices.ContainsFunc(args, func(arg any) bool {
		err, ok := arg.(error)
		return ok && IsUsageError(err)
	})
}

var serverCodeShape = regexp.MustCompile(`^[a-z0-9_]+$`)

// IsServerErrorCode reports whether code has the shape accepted for a server error code.
func IsServerErrorCode(code string) bool { return serverCodeShape.MatchString(code) }

// HTTPErrorCode is the synthetic code for a server or proxy answer that carried none.
func HTTPErrorCode(status int) string {
	return fmt.Sprintf("http_%d", status)
}

func ClassifyError(err error) string {
	if code := StructuredErrorCode(err); code != "" {
		return code
	}
	if errors.Is(err, ErrNotLoggedIn) {
		return ErrorCodeNotLoggedIn
	}
	if status := HTTPStatusCode(err); status > 0 {
		return HTTPErrorCode(status)
	}
	if isTransportError(err) {
		return ErrorCodeNetwork
	}
	return ErrorCodeCLI
}

// isTransportError reports a request that never got an HTTP answer. It excludes context.Canceled,
// the caller's choice, and a bare net.Error, which syscall.Errno also satisfies.
func isTransportError(err error) bool {
	var (
		dnsErr    *net.DNSError
		unknownCA x509.UnknownAuthorityError
		hostErr   x509.HostnameError
		invalid   x509.CertificateInvalidError
		verifyErr *tls.CertificateVerificationError
		recordErr tls.RecordHeaderError
	)
	if errors.Is(err, context.Canceled) {
		return false
	}
	return isRemoteOpError(err) || errors.As(err, &dnsErr) || isRemoteURLError(err) ||
		errors.As(err, &unknownCA) || errors.As(err, &hostErr) || errors.As(err, &invalid) ||
		errors.As(err, &verifyErr) || errors.As(err, &recordErr) ||
		errors.Is(err, context.DeadlineExceeded)
}

// isRemoteOpError excludes local ops such as listen, which say nothing about a peer.
func isRemoteOpError(err error) bool {
	var opErr *net.OpError
	if !errors.As(err, &opErr) {
		return false
	}
	switch opErr.Op {
	case "dial", "read", "write", "proxyconnect":
		return true
	}
	return false
}

// isRemoteURLError excludes url.Parse failures, which never left the process.
func isRemoteURLError(err error) bool {
	var urlErr *url.Error
	return errors.As(err, &urlErr) && urlErr.Op != "parse"
}

type fieldsCarrier interface {
	ErrorFields() map[string]any
}

// HasFieldErrorCode reports whether the server's field_errors list an entry for field with code.
func HasFieldErrorCode(err error, field, code string) bool {
	fieldErrors, _ := serverErrorFields(err)["field_errors"].(map[string]any)
	return entriesHaveCode(fieldErrors[field], code)
}

// HasFieldErrorCodeUnder reports whether the server's field_errors list one of
// codes for field or for a path under it, such as "scopes.0" under "scopes".
func HasFieldErrorCodeUnder(err error, field string, codes ...string) bool {
	fieldErrors, _ := serverErrorFields(err)["field_errors"].(map[string]any)
	for path, entries := range fieldErrors {
		if (path == field || strings.HasPrefix(path, field+".")) && entriesHaveCode(entries, codes...) {
			return true
		}
	}
	return false
}

func entriesHaveCode(value any, codes ...string) bool {
	entries, _ := value.([]any)
	for _, entry := range entries {
		if item, ok := entry.(map[string]any); ok {
			if code, ok := item["code"].(string); ok && slices.Contains(codes, code) {
				return true
			}
		}
	}
	return false
}

func serverErrorFields(err error) map[string]any {
	for e := range errorChain(err) {
		if carrier, ok := e.(fieldsCarrier); ok {
			if fields := carrier.ErrorFields(); len(fields) > 0 {
				return fields
			}
		}
	}
	return nil
}

// ServiceTokenAccountMessage describes the fixed account on a service token's ACL.
func ServiceTokenAccountMessage(field string) string {
	if field == "groupname" {
		return "the group must be the token's application account's own group (code: " + ServiceTokenAccountNotOwn + ")"
	}
	return "the account must be the token's application account (code: " + ServiceTokenAccountNotOwn + ")"
}
