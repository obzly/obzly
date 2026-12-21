package sso_services

import (
	"net/url"
	"testing"

	sso_dto "obzly/internal/features/users/sso/dto"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
)

// Only "mfa" or two different factor classes count: a single factor (an
// email or SMS code, a hardware key) does not, however strong.
func Test_AMRShowsMFA_NeedsMFAOrTwoFactorClasses(t *testing.T) {
	cases := map[string]struct {
		amr  any
		want bool
	}{
		"mfa":                     {[]any{"mfa"}, true},
		"password and otp":        {[]any{"pwd", "otp"}, true},
		"password and email code": {[]any{"pwd", "email_otp"}, true},
		"key and fingerprint":     {[]any{"hwk", "fpt"}, true},
		"string form":             {"pwd MFA", true},
		"hardware key alone":      {[]any{"hwk"}, false},
		"sms alone":               {[]any{"sms"}, false},
		"email code alone":        {[]any{"email_otp"}, false},
		"two possession factors":  {[]any{"otp", "hwk"}, false},
		"password alone":          {[]any{"pwd"}, false},
		"unknown":                 {[]any{"fed"}, false},
		"none":                    {nil, false},
	}
	for name, tc := range cases {
		assert.Equal(t, tc.want, amrShowsMFA(tc.amr), name)
	}
}

func Test_HandleCallback_WithoutSubject_Rejected(t *testing.T) {
	fake := newFakeOIDCServer(t, "test-client-id")
	connector := setUpConnector(t, fake)
	code := fake.IssueCode("", "person@example.com", "Test Person")
	state, err := fake.signStateForTest(connector.ID)
	require.NoError(t, err)

	_, err = GetConnectorService().HandleCallback(&sso_dto.SSOCallbackRequestDTO{
		State: state, Code: code, RedirectUri: "http://localhost/callback",
	})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "subject")
}

// The authorize URL carries the S256 challenge of the verifier handed to the
// browser, and the callback redeems the code with that verifier.
func Test_SSOSignIn_UsesPKCE(t *testing.T) {
	fake := newFakeOIDCServer(t, "test-client-id")
	connector := setUpConnector(t, fake)

	list, err := GetConnectorService().ListPublicConnectors("http://localhost/callback")
	require.NoError(t, err)
	var public *sso_dto.PublicConnectorDTO
	for _, candidate := range list.Connectors {
		if candidate.ID == connector.ID {
			public = candidate
		}
	}
	require.NotNil(t, public)
	require.NotEmpty(t, public.CodeVerifier)
	authorize, err := url.Parse(public.AuthorizeURL)
	require.NoError(t, err)
	assert.Equal(t, oauth2.S256ChallengeFromVerifier(public.CodeVerifier), authorize.Query().Get("code_challenge"))
	assert.Equal(t, "S256", authorize.Query().Get("code_challenge_method"))

	code := fake.IssueCode("user-pkce", "person@example.com", "Test Person")
	state, err := fake.signStateForTest(connector.ID)
	require.NoError(t, err)
	_, err = GetConnectorService().HandleCallback(&sso_dto.SSOCallbackRequestDTO{
		State: state, Code: code, RedirectUri: "http://localhost/callback", CodeVerifier: public.CodeVerifier,
	})
	require.NoError(t, err)
	assert.Equal(t, public.CodeVerifier, fake.lastVerifier)
}
