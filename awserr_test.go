package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/smithy-go"
)

func TestAWSProfiles(t *testing.T) {
	dir := isolateAWS(t)
	os.WriteFile(filepath.Join(dir, "config"), []byte(`[default]
region = us-east-1
[profile prod]
sso_session = corp
[sso-session corp]
sso_start_url = https://example.awsapps.com/start
[ profile  dev ]
`), 0o600)
	os.WriteFile(filepath.Join(dir, "credentials"), []byte("[legacy]\naws_access_key_id = x\n[prod]\n"), 0o600)
	if got := strings.Join(awsProfiles(), ","); got != "default,prod,dev,legacy" {
		t.Errorf("profiles = %s", got)
	}
}

func TestExplainAWS(t *testing.T) {
	ctx := context.Background()

	t.Run("no such profile", func(t *testing.T) {
		dir := isolateAWS(t)
		os.WriteFile(filepath.Join(dir, "config"), []byte("[profile prod]\n[profile staging]\n"), 0o600)
		_, err := config.LoadDefaultConfig(ctx, config.WithSharedConfigProfile("prdo"))
		got := explainAWS(err, "prdo")
		if !strings.Contains(got.Error(), `no AWS profile named "prdo"`) || !strings.Contains(got.Error(), "prod, staging") {
			t.Errorf("got %v", got)
		}
		var raw config.SharedConfigProfileNotExistError
		if !errors.As(got, &raw) {
			t.Error("the SDK error is no longer underneath")
		}
	})

	// No token in the SSO cache needs no network to fail.
	t.Run("SSO sign-in missing or expired", func(t *testing.T) {
		dir := isolateAWS(t)
		t.Setenv("HOME", dir)
		os.WriteFile(filepath.Join(dir, "config"), []byte(`[profile dev]
sso_session = corp
sso_account_id = 111111111111
sso_role_name = ReadOnly
region = us-east-1
[sso-session corp]
sso_start_url = https://example.awsapps.com/start
sso_region = us-east-1
`), 0o600)
		cfg, err := config.LoadDefaultConfig(ctx, config.WithSharedConfigProfile("dev"))
		if err != nil {
			t.Fatal(err)
		}
		_, err = cfg.Credentials.Retrieve(ctx)
		if got := explainAWS(err, "dev"); !strings.Contains(got.Error(), `"aws sso login --profile dev"`) {
			t.Errorf("got %v", got)
		}
	})

	t.Run("no credentials at all", func(t *testing.T) {
		isolateAWS(t)
		cfg, err := config.LoadDefaultConfig(ctx)
		if err != nil {
			t.Fatal(err)
		}
		_, err = cfg.Credentials.Retrieve(ctx)
		got := explainAWS(err, "")
		if !strings.Contains(got.Error(), "no AWS credentials found") || !strings.Contains(got.Error(), "aws configure sso") {
			t.Errorf("got %v", got)
		}
	})

	op := func(service, operation, code, msg string) error {
		return &smithy.OperationError{ServiceID: service, OperationName: operation, Err: &smithy.GenericAPIError{Code: code, Message: msg}}
	}
	for _, tc := range []struct {
		name string
		err  error
		want []string
	}{
		{"Cost Explorer off", op("Cost Explorer", "GetCostAndUsage", "AccessDeniedException", "User not enabled for cost explorer access"),
			[]string{"Cost Explorer is not turned on", "AccessDeniedException"}},
		{"member account", op("Cost Explorer", "GetCostAndUsage", "AccessDeniedException", "Linked account doesn't have access to cost explorer."),
			[]string{"management (payer) account"}},
		{"missing permission", op("EC2", "DescribeVolumes", "UnauthorizedOperation", "You are not authorized to perform this operation."),
			[]string{`profile "ops" are not allowed to call ec2:DescribeVolumes`, "whatspend policy"}},
		{"expired keys", op("Cost Explorer", "GetCostAndUsage", "ExpiredTokenException", "The security token included in the request is expired"),
			[]string{"have expired", "aws sso login --profile ops"}},
		{"bad keys", op("Cost Explorer", "GetCostAndUsage", "UnrecognizedClientException", "The security token included in the request is invalid."),
			[]string{"did not accept", "aws sts get-caller-identity --profile ops"}},
		{"SSO session ended", op("SSO", "GetRoleCredentials", "UnauthorizedException", "Session token not found or invalid"),
			[]string{"aws sso login --profile ops"}},
	} {
		got := explainAWS(tc.err, "ops").Error()
		for _, w := range tc.want {
			if !strings.Contains(got, w) {
				t.Errorf("%s: %q lacks %q", tc.name, got, w)
			}
		}
	}

	if got := withProfile("aws sso login", "it's prod"); got != `aws sso login --profile 'it'\''s prod'` {
		t.Errorf("quoted = %s", got)
	}

	// Anything else passes through as it was.
	plain := errors.New("Throttling")
	if explainAWS(plain, "ops") != plain {
		t.Error("an unknown error was rewritten")
	}
	if explainAWS(nil, "") != nil {
		t.Error("nil became an error")
	}
}
