package users_services

import "fmt"

// CheckOAuthCallbackRate limits the GitHub and Google callbacks per client IP
// like the SSO callback: each one costs an outbound token call.
func (s *UserService) CheckOAuthCallbackRate(provider, clientIP string) error {
	if clientIP == "" {
		return nil
	}
	limited, err := countRequest("oauth-callback-ip:"+provider+":"+clientIP, maxSSOCallbacksPerIP, ssoCallbackWindow)
	if err != nil {
		return fmt.Errorf("failed to check sign-in rate limit: %w", err)
	}
	if limited {
		return ErrLoginRateLimited
	}
	return nil
}
