package aicontent

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func Test_Redact_SecretsCardsEmailsAndPhones_AreReplaced(t *testing.T) {
	cases := map[string]string{
		"mail a.rivera@example.com now":                         "mail [EMAIL] now",
		"key sk-ant-api03-abcdefghijklmnopqrstuv":               "key [KEY]",
		"aws AKIAABCDEFGHIJKLMNOP done":                         "aws [KEY] done",
		"Authorization: Bearer abcdefghijklmnop1234":            "Authorization: Bearer [TOKEN]",
		"password=hunter22hunter":                               "password=[SECRET]",
		`api_key: "abcdef123456"`:                               `api_key: "[SECRET]"`,
		"card 4111 1111 1111 1111 ok":                           "card [CARD] ok",
		"call +1 415-555-0123 today":                            "call [PHONE] today",
		"jwt eyJhbGciOiJIUzI1.eyJzdWIiOiIxMjM0.SflKxwRJSMeKKF2": "jwt [TOKEN]",
	}
	for input, want := range cases {
		assert.Equal(t, want, Redact(input), input)
	}
}

func Test_Redact_OrdinaryNumbersAndText_AreKept(t *testing.T) {
	for _, text := range []string{
		"order 1234567890123 shipped", // 13 digits, fails the card check
		"version 1.3.4 released on 2026-12-20",
		"took 1500 ms for 42 tokens",
	} {
		assert.Equal(t, text, Redact(text))
	}
}
