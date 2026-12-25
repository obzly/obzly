package rum_receiving

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_MaskText_SharedCases_MatchTheBrowserScript(t *testing.T) {
	raw, err := os.ReadFile("../core/testdata/mask_texts.json")
	require.NoError(t, err)
	var cases []struct{ In, Out string }
	require.NoError(t, json.Unmarshal(raw, &cases))
	require.NotEmpty(t, cases)

	for _, test := range cases {
		masked := maskText(test.In)
		assert.Equal(t, test.Out, masked, test.In)
		// The script has masked it already.
		assert.Equal(t, masked, maskText(masked), "masking again changes nothing: %s", test.In)
	}
}

// Twice the text in about twice the time, where a pattern that starts over at
// every character would need four times as long.
func Test_SafeText_HostileText_TakesTimeInProportionToItsLength(t *testing.T) {
	fastest := func(text string) time.Duration {
		best := time.Hour
		for range 3 {
			began := time.Now()
			maskText(text)
			best = min(best, time.Since(began))
		}
		return best
	}
	for _, piece := range []string{
		"/", "http://", "https://a/", ":1", "/a:1:1", "1 ", "a", "a%40", "a@", "a@b.", "?a", "&a=", "#", "eyJ", "-eyJaaaaa",
		"eyJaaaaa.", "bearer ", "basic a", "authorization", "authorization:basic ", `authorization\ `, "a@1.2.3-", "token", "token=", `token="`, `token':'`, `token\`, `\"`, "at :1:1 ",
	} {
		short, long := strings.Repeat(piece, 8<<10/len(piece)), strings.Repeat(piece, 64<<10/len(piece))
		// 8 times as long; the square would be 64 times. Tried again, since other
		// tests running at the same time can slow down one attempt.
		inProportion := func() bool { return fastest(long) < 40*fastest(short)+5*time.Millisecond }
		assert.True(t, inProportion() || inProportion() || inProportion(), piece)
	}
}

func Test_ErrorGroup_SameErrorWithOtherValuesOrLines_IsOneGroup(t *testing.T) {
	const message = "Order 42 of 'alex' (id 3f2504e0-4f89-41d3-9a0c-0305e82c3301) not found"
	const stack = "NotFound: x\n    at load (https://shop.example.com/assets/index-BxK9s2Qd.js:10:5)\n    at main (https://a/b.js:1:1)"
	group := errorGroup("NotFound", message, stack)
	assert.Regexp(t, "^[0-9a-f]{16}$", group)

	same := map[string]string{
		"values": errorGroup("NotFound", "Order 7 of 'kim' (id 00000000-4f89-41d3-9a0c-0305e82c3301) not found", stack),
		"line":   errorGroup("NotFound", message, strings.Replace(stack, ":10:5", ":99:1", 1)),
		"host":   errorGroup("NotFound", message, strings.Replace(stack, "shop.example.com", "eu.example.com", 1)),
		"build":  errorGroup("NotFound", message, strings.Replace(stack, "BxK9s2Qd", "Zz81kQpa", 1)),
		"caller": errorGroup("NotFound", message, strings.Replace(stack, "b.js", "c.js", 1)),
		"Firefox": errorGroup("NotFound", message,
			"load@https://shop.example.com/assets/index-BxK9s2Qd.js:10:5\nmain@https://a/b.js:1:1"),
	}
	for name, other := range same {
		assert.Equal(t, group, other, name)
	}
	for name, other := range map[string]string{
		"name":     errorGroup("TypeError", message, stack),
		"message":  errorGroup("NotFound", "Cart 42 not found", stack),
		"function": errorGroup("NotFound", message, strings.Replace(stack, "load", "save", 1)),
		"file":     errorGroup("NotFound", message, strings.Replace(stack, "index-", "cart-", 1)),
		"no stack": errorGroup("NotFound", message, ""),
	} {
		assert.NotEqual(t, group, other, name)
	}
}

// The same mistake in the same place, as each browser family writes it down.
func Test_ErrorGroup_SameErrorInAnotherBrowser_IsOneGroup(t *testing.T) {
	const chrome = "Error: no\n    at %s (https://shop.example.com/assets/index-BxK9s2Qd.js:10:5)"
	const firefox = "%s@https://shop.example.com/assets/index-BxK9s2Qd.js:10:11\n"
	unnamed := errorGroup("Error", "no", "Error: no\n    at https://shop.example.com/assets/index-BxK9s2Qd.js:10:5")
	pay := errorGroup("Error", "no", fmt.Sprintf(firefox, "pay"))
	assert.NotEqual(t, unnamed, pay)

	for _, name := range []string{
		"HTMLButtonElement.<anonymous>", "Object.<anonymous>", "new <anonymous>", "<anonymous>", "async <anonymous>", "anonymous",
	} {
		assert.Equal(t, unnamed, errorGroup("Error", "no", fmt.Sprintf(chrome, name)), name)
	}
	for _, name := range []string{"", "anonymous", "pay/<", "pay/</<", "global code", "module code"} {
		assert.Equal(t, unnamed, errorGroup("Error", "no", fmt.Sprintf(firefox, name)), name)
	}
	for _, name := range []string{"pay", "Cart.pay", "async Cart.pay", "new pay", "Object.pay [as onclick]"} {
		assert.Equal(t, pay, errorGroup("Error", "no", fmt.Sprintf(chrome, name)), name)
	}
}

func Test_FirstFrame_ReadsBothStackStyles(t *testing.T) {
	for stack, want := range map[string][2]string{
		"":                      {"", ""},
		"Error: at the door":    {"", ""},
		"E\n    at <anonymous>": {"", ""},
		"E\n    at async Cart.pay (https://a.example/cart.js:1:2)": {"Cart.pay", "/cart.js"},
		"E\n    at https://a.example/static/cart.js:1:2":           {"", "/static/cart.js"},
		"@https://a.example/cart.js:1:2":                           {"", "/cart.js"},
		"pay@https://a.example/cart.js:1:2\nx@https://b/c.js:3:4":  {"pay", "/cart.js"},
	} {
		function, file := firstFrame(stack)
		assert.Equal(t, want, [2]string{function, file}, stack)
	}
}
