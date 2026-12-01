package logger

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestRedactArgs(t *testing.T) {
	tests := []struct {
		name string
		in   []string
		want []string
	}{
		{
			name: "cloud-api startup flags",
			in: []string{"--env", "mainnet", "--port", "8443", "--auth-header", "c2VjcmV0MQ==",
				"--log-file-level", "TRACE", "--rpc-auth-header", "c2VjcmV0Mg=="},
			want: []string{"--env", "mainnet", "--port", "8443", "--auth-header", redactedValue,
				"--log-file-level", "TRACE", "--rpc-auth-header", redactedValue},
		},
		{
			name: "equals form keeps the flag name and dashes",
			in:   []string{"--grpc-password=hunter2", "-dbdsn=user:pw@tcp(db)/x", "--grpc-port=5001"},
			want: []string{"--grpc-password=" + redactedValue, "-dbdsn=" + redactedValue, "--grpc-port=5001"},
		},
		{
			name: "every known secret flag",
			in: []string{"--cloud-api-auth-header", "a", "--bundle-simulation-auth-header", "b",
				"--club48-gas-reward-api-key", "c", "--private-key", "d", "--dbdsn", "e", "--grpc-password", "f"},
			want: []string{"--cloud-api-auth-header", redactedValue, "--bundle-simulation-auth-header", redactedValue,
				"--club48-gas-reward-api-key", redactedValue, "--private-key", redactedValue, "--dbdsn", redactedValue,
				"--grpc-password", redactedValue},
		},
		{
			name: "case-insensitive flag names",
			in:   []string{"--Auth-Header", "x"},
			want: []string{"--Auth-Header", redactedValue},
		},
		{
			name: "sensitive bool flag followed by another flag is left alone",
			in:   []string{"--auth-required", "--port", "8443"},
			want: []string{"--auth-required", "--port", "8443"},
		},
		{
			name: "sensitive flag as last argument without a value",
			in:   []string{"--port", "8443", "--auth-header"},
			want: []string{"--port", "8443", "--auth-header"},
		},
		{
			name: "non-secret flags that merely contain 'private' are kept",
			in:   []string{"--private-orders-stream-enabled", "--private-ip", "10.0.0.1"},
			want: []string{"--private-orders-stream-enabled", "--private-ip", "10.0.0.1"},
		},
		{
			name: "arguments after -- are positional and kept",
			in:   []string{"--auth-header", "x", "--", "--auth-header", "y"},
			want: []string{"--auth-header", redactedValue, "--", "--auth-header", "y"},
		},
		{
			name: "empty",
			in:   []string{},
			want: []string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := make([]string, len(tt.in))
			copy(in, tt.in)
			got := RedactArgs(tt.in)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, in, tt.in, "input must not be modified")
		})
	}
}

// The joined form that Init logs must not contain any secret value.
func TestRedactArgsJoinedHasNoSecrets(t *testing.T) {
	secrets := []string{"c2VjcmV0MQ==", "c2VjcmV0Mg==", "hunter2"}
	args := []string{"--auth-header", secrets[0], "--rpc-auth-header=" + secrets[1], "--grpc-password", secrets[2], "--env", "mainnet"}

	joined := strings.Join(RedactArgs(args), " ")

	for _, s := range secrets {
		assert.NotContains(t, joined, s)
	}
	assert.Contains(t, joined, "--env mainnet")
}
