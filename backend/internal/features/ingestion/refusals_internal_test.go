package ingestion

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func Test_RefusedDTOs_RUMLimits_AreRetriedUntilTheDayIsOver(t *testing.T) {
	retried := map[string]bool{}
	for _, refused := range refusedDTOs([]refusalRow{
		{Signal: SignalRUM, Reason: RUMAddressLimitReason}, {Signal: SignalRUM, Reason: RUMEventLimitReason},
		{Signal: SignalRUM, Reason: "RUM_DAILY_LIMIT"},
	}) {
		retried[refused.Reason] = refused.Retried
	}
	assert.Equal(t, map[string]bool{
		"RUM_ADDRESS_LIMIT": true, "RUM_EVENT_LIMIT": true, "RUM_DAILY_LIMIT": false,
	}, retried)
}
