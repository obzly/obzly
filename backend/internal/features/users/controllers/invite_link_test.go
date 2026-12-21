package users_controllers

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// Regression: without PUBLIC_URL the emailed link was built from the request's Host.
func Test_InviteLink_WithoutPublicURL_SendsNoLink(t *testing.T) {
	link, ok := inviteLink("", "token", "pat@example.com")

	assert.False(t, ok)
	assert.Empty(t, link)
}

// The token rides in the fragment, so it never reaches a server's or proxy's request log.
func Test_InviteLink_WithPublicURL_PutsTheEscapedTokenInTheFragment(t *testing.T) {
	link, ok := inviteLink("https://obzly.example.com/", "a+b/c", "pat+1@example.com")

	assert.True(t, ok)
	assert.Equal(t, "https://obzly.example.com/#invite=a%2Bb%2Fc&email=pat%2B1%40example.com", link)
}
