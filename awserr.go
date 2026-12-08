package main

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials/ssocreds"
	"github.com/aws/smithy-go"
)

// awsHint is an AWS SDK error retold as what went wrong and what to do
// about it. The SDK's own error stays underneath for errors.As.
type awsHint struct {
	msg string
	err error
}

func (h awsHint) Error() string { return h.msg }
func (h awsHint) Unwrap() error { return h.err }

// awsProfile is the profile in use: the -profile flag, else the one the
// environment names. Empty means the default profile.
func awsProfile(flagValue string) string {
	for _, p := range []string{flagValue, os.Getenv("AWS_PROFILE"), os.Getenv("AWS_DEFAULT_PROFILE")} {
		if p = strings.TrimSpace(p); p != "" {
			return p
		}
	}
	return ""
}

// withProfile adds --profile to an AWS CLI command when one is in use,
// quoted for the shell when it needs to be.
func withProfile(cmd, profile string) string {
	if profile == "" {
		return cmd
	}
	if strings.Trim(profile, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._-@+") != "" {
		profile = "'" + strings.ReplaceAll(profile, "'", `'\''`) + "'"
	}
	return cmd + " --profile " + profile
}

// iamPrefix maps the SDK's service IDs to IAM action prefixes, so a
// refusal can name the action to allow.
var iamPrefix = map[string]string{
	"Cost Explorer":             "ce",
	"EC2":                       "ec2",
	"Elastic Load Balancing v2": "elasticloadbalancing",
	"CloudWatch":                "cloudwatch",
	"CloudWatch Logs":           "logs",
}

// explainAWS retells the AWS errors people commonly hit (no sign-in, an
// expired one, a missing profile or permission, Cost Explorer turned off)
// in plain words with the next step. Other errors pass through unchanged.
func explainAWS(err error, profile string) error {
	if err == nil {
		return nil
	}
	var hint awsHint
	if errors.As(err, &hint) {
		return err
	}
	var noProfile config.SharedConfigProfileNotExistError
	var expiredSSO *ssocreds.InvalidTokenError
	var api smithy.APIError
	say := func(format string, a ...any) error { return awsHint{fmt.Sprintf(format, a...), err} }
	switch {
	case errors.As(err, &noProfile):
		return say("there is no AWS profile named %q; %s", noProfile.Profile, profileChoice())
	// Profiles with an sso_session (what "aws configure sso" writes) fail
	// with untyped errors that all name the SSO token; an expiry the SSO
	// service itself notices comes back as one of its errors.
	case errors.As(err, &expiredSSO) || strings.Contains(err.Error(), "SSO token") || ssoServiceError(err):
		return say("the AWS SSO sign-in for %s has expired or was never made: run %q, then try again", profileName(profile), withProfile("aws sso login", profile))
	case strings.Contains(err.Error(), "no EC2 IMDS role found"):
		return awsHint{noAWSCredentials().Error(), err}
	case errors.As(err, &api):
		code := api.ErrorCode()
		switch code {
		case "ExpiredToken", "ExpiredTokenException", "RequestExpired":
			return say("the AWS credentials for %s have expired: sign in again (with SSO, run %q) and try again (AWS: %s)", profileName(profile), withProfile("aws sso login", profile), code)
		case "InvalidClientTokenId", "UnrecognizedClientException", "InvalidAccessKeyId", "AuthFailure", "SignatureDoesNotMatch", "IncompleteSignature":
			return say("AWS did not accept the credentials for %s; %q shows which ones are in use (AWS: %s)", profileName(profile), withProfile("aws sts get-caller-identity", profile), code)
		case "DataUnavailableException":
			return say("Cost Explorer has no data for this account yet; it fills in within about a day of being turned on (AWS: %s)", code)
		case "AccessDeniedException", "AccessDenied", "UnauthorizedOperation", "UnauthorizedAccess":
			msg := strings.ToLower(api.ErrorMessage())
			switch {
			case strings.Contains(msg, "not enabled for cost explorer"):
				return say("Cost Explorer is not turned on for this account, or IAM access to billing is off: open Cost Explorer once in the AWS console (Billing and Cost Management) as the account's admin and allow about a day for data; for IAM users and roles, also turn on \"IAM user and role access to Billing information\" in the account settings (AWS: %s)", code)
			case strings.Contains(msg, "linked account") || strings.Contains(msg, "access to cost explorer"):
				return say("this account belongs to an AWS Organization that does not let member accounts use Cost Explorer: run whatspend with the management (payer) account, or ask its admin to allow member access (AWS: %s)", code)
			}
			return say("the credentials for %s are not allowed to call %s; \"whatspend policy\" prints a read-only IAM policy with every call whatspend makes (AWS: %s)", profileName(profile), iamAction(err), code)
		}
	}
	return err
}

func profileName(profile string) string {
	if profile == "" {
		return "the default AWS profile"
	}
	return fmt.Sprintf("profile %q", profile)
}

func ssoServiceError(err error) bool {
	var op *smithy.OperationError
	return errors.As(err, &op) && (op.ServiceID == "SSO" || op.ServiceID == "SSO OIDC")
}

func iamAction(err error) string {
	var op *smithy.OperationError
	if errors.As(err, &op) {
		if p, ok := iamPrefix[op.ServiceID]; ok {
			return p + ":" + op.OperationName
		}
	}
	return "this AWS action"
}

// noAWSCredentials is the error for when nothing says how to sign in to AWS.
func noAWSCredentials() error {
	return errors.New("no AWS credentials found; " + profileChoice())
}

// profileChoice says how to pick a profile, naming the user's own.
func profileChoice() string {
	names := awsProfiles()
	if len(names) == 0 {
		return `set up the AWS CLI first ("aws configure sso", or "aws configure" for access keys), then pass -profile NAME`
	}
	const show = 8
	list := strings.Join(names[:min(len(names), show)], ", ")
	if len(names) > show {
		list += fmt.Sprintf(" and %d more", len(names)-show)
	}
	return "pass -profile with one of your AWS profiles: " + list
}

// awsProfiles lists the profiles in the AWS CLI's config and credentials
// files, in the order found, without duplicates.
func awsProfiles() []string {
	cfgFile := os.Getenv("AWS_CONFIG_FILE")
	if cfgFile == "" {
		cfgFile = config.DefaultSharedConfigFilename()
	}
	credFile := os.Getenv("AWS_SHARED_CREDENTIALS_FILE")
	if credFile == "" {
		credFile = config.DefaultSharedCredentialsFilename()
	}
	var names []string
	for _, f := range []struct {
		path     string
		isConfig bool
	}{{cfgFile, true}, {credFile, false}} {
		data, err := os.ReadFile(f.path)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(data), "\n") {
			line = strings.TrimSpace(line)
			if !strings.HasPrefix(line, "[") || !strings.HasSuffix(line, "]") {
				continue
			}
			name := strings.TrimSpace(line[1 : len(line)-1])
			// In the config file only "default" stands alone; other
			// profiles are "profile NAME", and sections such as
			// "sso-session NAME" are not profiles.
			if f.isConfig && name != "default" {
				rest, ok := strings.CutPrefix(name, "profile ")
				if !ok {
					continue
				}
				name = strings.TrimSpace(rest)
			}
			if name = clean(name); name != "" && !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
	}
	return names
}
