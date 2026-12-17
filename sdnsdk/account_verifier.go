package sdnsdk

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/bloXroute-Labs/bxcommon-go/v2/types"
)

const (
	accountAuthPath = "/accounts/auth"
	// maxAccountAuthResponse bounds how much of a response is read; the real answer is a few dozen bytes.
	maxAccountAuthResponse = 64 << 10
)

// ErrInvalidCredentials means the SDN rejected an account's credentials. Every other error from an
// account authorization means there was no verdict.
var ErrInvalidCredentials = errors.New("invalid account credentials")

// StatusError is a non-2xx answer from the SDN to an account authorization, whatever its body holds.
type StatusError struct {
	StatusCode int
	Status     string
}

func (e *StatusError) Error() string { return "SDN account authorization answered " + e.Status }

// AccountVerifier asks the SDN whether an account's secret is right. It keeps one http.Client, so
// unlike SDNHTTP.AuthorizeAccount it reuses connections between calls.
type AccountVerifier struct {
	client *http.Client
	url    string
}

// NewAccountVerifier returns an AccountVerifier for the SDN at sdnURL. client must carry the
// service's SDN client certificate; bound each call with its timeout or the context.
func NewAccountVerifier(client *http.Client, sdnURL string) *AccountVerifier {
	return &AccountVerifier{client: client, url: strings.TrimRight(sdnURL, "/") + accountAuthPath}
}

// AuthorizeAccount returns nil for a verified secret and ErrInvalidCredentials for a rejected one.
// A non-2xx answer is a *StatusError (a 503 is ErrSDNUnavailable as well), and any other error means
// the SDN could not be reached or its answer could not be read. No error contains the secret.
func (v *AccountVerifier) AuthorizeAccount(ctx context.Context, accountID types.AccountID, secretHash string) error {
	body, err := json.Marshal(struct {
		AccountID  types.AccountID `json:"account_id"`
		SecretHash string          `json:"secret_hash"`
	}{accountID, secretHash})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, v.url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := v.client.Do(req)
	if err != nil {
		return fmt.Errorf("could not authorize account with SDN: %w", err)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxAccountAuthResponse))
	if closeErr := resp.Body.Close(); err == nil {
		err = closeErr
	}

	// The status decides a non-2xx, whatever happened to its body.
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		statusErr := &StatusError{StatusCode: resp.StatusCode, Status: resp.Status}
		if resp.StatusCode == http.StatusServiceUnavailable {
			return fmt.Errorf("%w: %w", ErrSDNUnavailable, statusErr)
		}
		return statusErr
	}
	if err != nil {
		return fmt.Errorf("could not read SDN account authorization: %w", err)
	}
	var result struct {
		Status *bool `json:"status"`
	}
	if err = json.Unmarshal(raw, &result); err != nil {
		return fmt.Errorf("could not decode SDN account authorization: %w", err)
	}
	if result.Status == nil {
		return errors.New("could not decode SDN account authorization: no status")
	}
	if !*result.Status {
		return ErrInvalidCredentials
	}
	return nil
}
