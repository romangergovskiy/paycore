package merchants

import (
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestCreateCommandValidate(t *testing.T) {
	user := uuid.MustParse("018f47a1-b8d1-7abc-8def-0123456789ab")
	tests := []struct {
		name string
		cmd  CreateCommand
		want bool
	}{
		{name: "valid", cmd: CreateCommand{UserID: user, LegalName: "Acme LLC", DisplayName: "Acme"}, want: true},
		{name: "nil user", cmd: CreateCommand{LegalName: "Acme LLC", DisplayName: "Acme"}},
		{name: "blank legal name", cmd: CreateCommand{UserID: user, LegalName: "  ", DisplayName: "Acme"}},
		{name: "NUL", cmd: CreateCommand{UserID: user, LegalName: "Acme\x00LLC", DisplayName: "Acme"}},
		{name: "long display name", cmd: CreateCommand{UserID: user, LegalName: "Acme LLC", DisplayName: strings.Repeat("x", 101)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.cmd.Validate() == nil
			if got != tt.want {
				t.Fatalf("valid = %v; want %v", got, tt.want)
			}
		})
	}
}

func TestIssueKeyCommandValidate(t *testing.T) {
	user := uuid.MustParse("018f47a1-b8d1-7abc-8def-0123456789ab")
	merchant := uuid.MustParse("018f47a1-b8d1-7abc-8def-0123456789ac")
	tests := []struct {
		name string
		cmd  IssueKeyCommand
		want bool
	}{
		{name: "valid", cmd: IssueKeyCommand{UserID: user, MerchantID: merchant, Scopes: []string{"payments:create", "payments:read"}, RequestKey: "key-1", RequestHash: make([]byte, 32)}, want: true},
		{name: "empty scopes", cmd: IssueKeyCommand{UserID: user, MerchantID: merchant, RequestKey: "key-1", RequestHash: make([]byte, 32)}},
		{name: "refund scope", cmd: IssueKeyCommand{UserID: user, MerchantID: merchant, Scopes: []string{"payments:refund"}, RequestKey: "key-1", RequestHash: make([]byte, 32)}, want: true},
		{name: "unknown scope", cmd: IssueKeyCommand{UserID: user, MerchantID: merchant, Scopes: []string{"payments:unknown"}, RequestKey: "key-1", RequestHash: make([]byte, 32)}},
		{name: "duplicate scope", cmd: IssueKeyCommand{UserID: user, MerchantID: merchant, Scopes: []string{"payments:create", "payments:create"}, RequestKey: "key-1", RequestHash: make([]byte, 32)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.cmd.Validate() == nil
			if got != tt.want {
				t.Fatalf("valid = %v; want %v", got, tt.want)
			}
		})
	}
}
