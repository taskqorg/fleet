package contract

import (
	"slices"
	"strconv"
	"strings"
)

// CallFailureClassesVersion is advertised by the gateway and stamps its split query refusals.
const CallFailureClassesVersion int64 = 1

const CallFailureClassesHeader = "X-Fleet-Call-Failure-Classes"

// CallSQLStateHeader carries the SQLSTATE of a failed SQL call to the gateway client.
const CallSQLStateHeader = "X-Fleet-Call-Sql-State"

const SQLReadBusy = "sql-read-busy"

type CallClass string

const (
	CallUnknown     CallClass = "unknown"
	CallCaller      CallClass = "caller"
	CallService     CallClass = "service"
	CallKey         CallClass = "key"
	CallNotEvidence CallClass = "not-evidence"
)

// GatewayBusyCode is a temporary refusal before the gateway sent the call upstream.
const GatewayBusyCode = "gateway-busy"

var callErrorCodes = map[CallClass][]string{
	CallCaller: {
		"bad-query", "query-refused", "bad-path", "file-not-found", "bad-request", "bad-telegram-media",
		"unknown-tool", "not-granted", "caller-cancelled", "unauthenticated", "file-expected",
		"length-required", "file-too-large", "stalled", "secret-found", "sha-mismatch", "bad-file-name",
		"http-route-not-granted", "upload-aborted", "reply-too-large", "client-stalled",
		"github-app-read-only", "site-operation-unknown", "site-operation-owner-only", "site-operation-not-granted", "service-unknown",
		"upload-id-invalid", "upload-busy", "upload-binding", "upload-offset", "upload-incomplete", "upload-committed",
	},
	CallKey: {
		"github-app-credential-unavailable", "github-app-mint-failed", "github-app-permission-mismatch", "github-app-token-rejected",
	},
	CallService: {
		"file-refused", "no-usable-key", "all-keys-cooling-down", "provider-timeout",
		"provider-unreachable", "provider-stalled", "provider-body", "provider-redirect",
		"http-policy-unavailable", "multipart-failed", "staging-failed", "spool-failed",
		"download-cut", "download-unfinished", "upload-unfinished", "commit-unconfirmed",
		"site-catalog-unavailable", "site-catalog-invalid", "server-command-unknown", "server-command-failed", "server-change-unconfirmed",
	},
	CallNotEvidence: {"intake-paused", "budget-reached", "draining", GatewayBusyCode, "upload-interrupted", "reply-not-stored", SQLReadBusy},
}

// CallErrorClass is the shared interpretation of a gateway error code.
func CallErrorClass(code string) CallClass {
	for class, codes := range callErrorCodes {
		if slices.Contains(codes, code) {
			return class
		}
	}
	if strings.HasPrefix(code, "access-") {
		return CallService
	}
	if status, ok := strings.CutPrefix(code, "key-disabled-"); ok && callHTTPStatus(status) != 0 {
		return CallKey
	}
	for _, prefix := range []string{"provider-", "http-"} {
		status, ok := strings.CutPrefix(code, prefix)
		if !ok {
			continue
		}
		switch n := callHTTPStatus(status); {
		case n == 0:
			return CallUnknown
		case n == 401 || n == 403 || n == 432 || n == 433:
			return CallKey
		case n == 429 || n >= 500:
			return CallService
		case n >= 400:
			return CallCaller
		default:
			return CallNotEvidence
		}
	}
	return CallUnknown
}

func callHTTPStatus(status string) int {
	if len(status) != 3 {
		return 0
	}
	n, err := strconv.Atoi(status)
	if err != nil || n < 100 || n > 599 {
		return 0
	}
	return n
}

// RecordedCallErrorClass honors the gateway's distinction between historical
// query refusals and the versioned caller-only refusal.
func RecordedCallErrorClass(code string, version *int64) CallClass {
	if code == "query-refused" && (version == nil || *version != CallFailureClassesVersion) {
		return CallUnknown
	}
	return CallErrorClass(code)
}

// CallErrorCodes enumerates the caller and non-evidence classes for storage filters.
// Service and unknown codes can be open-ended and always count as health evidence.
func CallErrorCodes(class CallClass) []string {
	codes := slices.Clone(callErrorCodes[class])
	for n := 100; n <= 599; n++ {
		for _, prefix := range []string{"provider-", "http-"} {
			code := prefix + strconv.Itoa(n)
			if CallErrorClass(code) == class {
				codes = append(codes, code)
			}
		}
	}
	return codes
}
