package discovery

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"obzly/internal/synthetics/spec"
)

const (
	azureReaderRoles = `{"value":[{"actions":["*/read"],"notActions":[]}]}`
	// Cost Management Reader sees the subscription, not what is in it.
	azureCostReaderRoles = `{"value":[{"actions":["Microsoft.CostManagement/*/read",
		"Microsoft.Resources/subscriptions/read"],"notActions":[]}]}`
	// Security Reader sees some resources (Defender's own), not the ones the checks look at.
	azureSecurityReaderRoles = `{"value":[{"actions":["Microsoft.Security/*/read",
		"Microsoft.Resources/subscriptions/resourceGroups/read"],"notActions":[]}]}`
	azureNoRoles = ""
)

// azureGroup is connection for a management group instead of its only subscription.
func azureGroup(connection spec.CloudConnection) spec.CloudConnection {
	connection.Scope, connection.ScopeID = "management_group", "mg-fabrikam"
	return connection
}

// emptyAzure is a subscription where Resource Graph finds no resource, for an identity with roles.
// Without any it doesn't see the subscription either.
func emptyAzure(t *testing.T, roles string, uses ...string) (spec.CloudConnection, Options) {
	t.Helper()
	imds := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"access_token":"arm-token"}`))
	}))
	t.Cleanup(imds.Close)
	management := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if refusedGetBody(w, r) {
			return
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/subscriptions/sub-1/providers/Microsoft.Authorization/permissions"):
			if roles == azureNoRoles {
				w.WriteHeader(http.StatusForbidden)
				fmt.Fprint(w, `{"error":{"code":"AuthorizationFailed","message":"no access"}}`)
				return
			}
			fmt.Fprint(w, roles)
		case strings.HasSuffix(r.URL.Path, "/Microsoft.ResourceGraph/resources"):
			var body struct {
				Query string `json:"query"`
			}
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			if strings.HasPrefix(body.Query, "resourcecontainers") && roles != azureNoRoles {
				fmt.Fprint(w, `{"data":[{"subscriptionId":"sub-1","name":"Fabrikam-Dev"}]}`)
				return
			}
			fmt.Fprint(w, `{"data":[]}`)
		default:
			fmt.Fprint(w, `{"value":[]}`)
		}
	}))
	t.Cleanup(management.Close)
	return spec.CloudConnection{ID: "conn-az", Name: "Fabrikam", Provider: spec.ProviderAzure,
		Scope: "subscription", ScopeID: "sub-1", Access: spec.AccessProbe,
		TenantID: "11111111-1111-1111-1111-111111111111", Uses: uses,
		Cost:    &spec.CostSettings{Source: spec.CostSourceAPI, Scope: spec.CostScopeAccount},
		Posture: &spec.PostureSettings{Source: spec.PostureSourceBaseline},
	}, Options{AzureIMDS: imds.URL, AzureManagement: management.URL}
}

func Test_CollectAdvice_AzureFindsNothingIdle_CountsAsCheckedOnlyWithReader(t *testing.T) {
	checked := func(roles string, group bool) (spec.AdviceSection, bool) {
		connection, options := emptyAzure(t, roles, spec.UseCost, spec.UseInventory)
		if group {
			connection = azureGroup(connection)
		}
		batch := CollectAdvice(context.Background(), connection, options, costNow).Batch
		read := false
		for _, scope := range batch.Read {
			read = read || scope.Section == spec.AdviceChecks
		}
		for _, section := range batch.Sections {
			if section.Section == spec.AdviceChecks {
				return section, read
			}
		}
		return spec.AdviceSection{}, read
	}

	for _, group := range []bool{false, true} {
		section, read := checked(azureReaderRoles, group)
		assert.Equal(t, spec.AdviceOK, section.State, section.Reason)
		assert.True(t, read, "an empty subscription has nothing idle left")

		for _, roles := range []string{azureCostReaderRoles, azureSecurityReaderRoles, azureNoRoles} {
			section, read = checked(roles, group)
			assert.Equal(t, spec.AdviceNeedsPermission, section.State)
			assert.Contains(t, section.Reason, "Reader")
			assert.False(t, read, "a disk that isn't seen isn't deleted, and nothing was saved")
		}
	}
}

func Test_CollectPosture_AzureBaselineFindsNothing_PassesOnlyWithReader(t *testing.T) {
	connection, options := emptyAzure(t, azureReaderRoles, spec.UsePosture)
	result := CollectPosture(context.Background(), connection, options, costNow)
	require.NotEmpty(t, result.Batch.Runs)
	for _, run := range result.Batch.Runs {
		assert.Equal(t, spec.PostureRunOK, run.Result, run.Reason)
	}
	assert.Equal(t, spec.UseOK, result.Scan.Uses[spec.UsePosture].State)

	for _, roles := range []string{azureCostReaderRoles, azureSecurityReaderRoles, azureNoRoles} {
		connection, options = emptyAzure(t, roles, spec.UsePosture)
		result = CollectPosture(context.Background(), connection, options, costNow)
		require.NotEmpty(t, result.Batch.Runs)
		for _, run := range result.Batch.Runs {
			assert.Equal(t, spec.PostureRunNeedsPermission, run.Result, "a pass would close the open findings")
		}
		assert.Equal(t, spec.UseNeedsPermission, result.Scan.Uses[spec.UsePosture].State)
		assert.Equal(t, []string{azureReaderRole}, result.Scan.Uses[spec.UsePosture].Missing)
	}
}

func Test_DiscoverAzure_WhenNothingIsLeft_SaysSoOnlyWithReader(t *testing.T) {
	deleted := Resource{Provider: spec.ProviderAzure, AccountID: "sub-1", Region: "westeurope",
		Type: "azure_virtual_machine", ID: "/subscriptions/sub-1/virtualmachines/last"}

	same := func(connection spec.CloudConnection) spec.CloudConnection { return connection }
	for scope, of := range map[string]func(spec.CloudConnection) spec.CloudConnection{
		"subscription": same, "management group": azureGroup,
	} {
		connection, options := emptyAzure(t, azureReaderRoles, spec.UseInventory)
		result := Discover(context.Background(), of(connection), options)
		assert.Equal(t, spec.UseOK, result.Scan.Uses[spec.UseInventory].State, scope)
		assert.Empty(t, KeepUnread([]Resource{deleted}, result), "the last resource of a "+scope+" is gone too")

		for _, roles := range []string{azureCostReaderRoles, azureSecurityReaderRoles, azureNoRoles} {
			connection, options = emptyAzure(t, roles, spec.UseInventory)
			for _, sample := range []bool{false, true} {
				options.Sample = sample
				result = Discover(context.Background(), of(connection), options)
				assert.Equal(t, []string{azureReaderRole}, result.Scan.Uses[spec.UseInventory].Missing, scope)
				assert.Len(t, KeepUnread([]Resource{deleted}, result), 1, "not seen isn't deleted")
			}
		}
	}
}

func Test_DiscoverAzure_Sample_AsksOneSubscriptionForItsRoles(t *testing.T) {
	asked := atomic.Int32{}
	azure := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/permissions") {
			asked.Add(1)
		}
		_, _ = w.Write([]byte(`{"access_token":"arm-token","value":[{"actions":["*/read"]}],"data":[
			{"id":"/vm-1","type":"Microsoft.Compute/virtualMachines","subscriptionId":"sub-1"},
			{"id":"/vm-2","type":"Microsoft.Compute/virtualMachines","subscriptionId":"sub-2"}]}`))
	}))
	defer azure.Close()
	connection := azureGroup(spec.CloudConnection{Provider: spec.ProviderAzure, Access: spec.AccessProbe,
		Uses: []string{spec.UseInventory}})
	options := Options{AzureIMDS: azure.URL, AzureManagement: azure.URL, Sample: true}

	assert.Len(t, Discover(context.Background(), connection, options).Resources, 2)
	assert.EqualValues(t, 1, asked.Load())
	options.Sample = false
	assert.Len(t, Discover(context.Background(), connection, options).Reads, 2)
	assert.EqualValues(t, 3, asked.Load())
}

func Test_CheckHealthAzure_AnUnreadableTypeElsewhere_DoesntHoldBackADeletion(t *testing.T) {
	azure := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		role := `"*/read"`
		if strings.HasPrefix(r.URL.Path, "/subscriptions/sub-a/") {
			role = `"Microsoft.Compute/*"`
		}
		_, _ = w.Write([]byte(`{"access_token":"arm-token","value":[{"actions":[` + role + `]}],"data":[
			{"id":"/a/vm-1","type":"Microsoft.Compute/virtualMachines","subscriptionId":"sub-a"}]}`))
	}))
	defer azure.Close()
	known := func(account, kind, id string) Resource {
		return Resource{Provider: spec.ProviderAzure, AccountID: account, Type: kind, ID: id}
	}
	result := CheckHealth(context.Background(), azureGroup(spec.CloudConnection{Provider: spec.ProviderAzure,
		Access: spec.AccessProbe, Uses: []string{spec.UseInventory}}), []Resource{
		known("sub-a", "azure_virtual_machine", "/a/vm-1"), known("sub-a", "azure_virtual_machine", "/a/vm-2"),
		known("sub-a", "azure_sql_database", "/a/db"), known("sub-b", "azure_sql_database", "/b/db"),
	}, Options{AzureIMDS: azure.URL, AzureManagement: azure.URL})

	gone := resourcesByID(result.Gone)
	assert.Len(t, gone, 2)
	assert.Contains(t, gone, "/a/vm-2")
	assert.Contains(t, gone, "/b/db")
	assert.NotZero(t, resourcesByID(result.Resources)["/a/db"].UnreadSince, "a database there isn't readable")
}

func Test_CheckHealthAzure_NotFound_IsGoneOnlyWithReader(t *testing.T) {
	known := []Resource{{Provider: spec.ProviderAzure, AccountID: "sub-1", Region: "westeurope",
		Type: "azure_virtual_machine", ID: "/subscriptions/sub-1/virtualmachines/last"}}

	connection, options := emptyAzure(t, azureReaderRoles, spec.UseInventory)
	result := CheckHealth(context.Background(), connection, known, options)
	assert.Len(t, result.Gone, 1, "the last resource of a subscription too")
	assert.Equal(t, spec.UseOK, result.Scan.Uses[spec.UseInventory].State)

	for _, roles := range []string{azureCostReaderRoles, azureSecurityReaderRoles, azureNoRoles} {
		connection, options = emptyAzure(t, roles, spec.UseInventory)
		result = CheckHealth(context.Background(), connection, known, options)
		assert.Empty(t, result.Gone)
		require.Len(t, result.Resources, 1)
		assert.NotZero(t, result.Resources[0].UnreadSince)
		assert.Equal(t, []string{azureReaderRole}, result.Scan.Uses[spec.UseInventory].Missing)
	}
}

func Test_AzureAccess_WhenItCantBeTold_NothingIsTrusted_AndTheScanSaysSo(t *testing.T) {
	connection, options := emptyAzure(t, "not json", spec.UseInventory, spec.UsePosture, spec.UseCost)

	inventory := Discover(context.Background(), connection, options)
	assert.Empty(t, inventory.Reads)
	assert.True(t, inventory.Scan.Incomplete)
	posture := CollectPosture(context.Background(), connection, options, costNow)
	for _, run := range posture.Batch.Runs {
		assert.Equal(t, spec.PostureRunError, run.Result)
	}
	assert.NotEmpty(t, posture.Scan.Errors)
	for _, read := range CollectAdvice(context.Background(), connection, options, costNow).Batch.Read {
		assert.NotEqual(t, spec.AdviceChecks, read.Section)
	}
}

func Test_AzurePermissions_Reads_OnlyWhereARoleCoversTheType(t *testing.T) {
	disks := "microsoft.compute/disks"
	for roles, want := range map[string]bool{
		azureReaderRoles:         true,
		azureCostReaderRoles:     false,
		azureSecurityReaderRoles: false,
		`{"value":[]}`:           false,
		`{"value":[{"actions":["*"],"notActions":["Microsoft.Authorization/*/Delete"]}]}`:                              true,
		`{"value":[{"actions":["Microsoft.Compute/disks/read"]}]}`:                                                     true,
		`{"value":[{"actions":["Microsoft.Compute/*/Read"]}]}`:                                                         true,
		`{"value":[{"actions":["Microsoft.Compute/*"]}]}`:                                                              true,
		`{"value":[{"actions":["Microsoft.Compute/virtualMachines/*"]}]}`:                                              false,
		`{"value":[{"actions":["Microsoft.Compute/disks/write"]}]}`:                                                    false,
		`{"value":[{"actions":["*/read"],"notActions":["Microsoft.Compute/*"]}]}`:                                      false,
		`{"value":[{"actions":["*/read"],"notActions":["Microsoft.OperationalInsights/workspaces/sharedKeys/read"]}]}`: true,
		`{"value":[{"actions":["*/read"],"notActions":["Microsoft.Compute/*"]},{"actions":["*/read"]}]}`:               true,
	} {
		var permissions azurePermissions
		require.NoError(t, json.Unmarshal([]byte(roles), &permissions))
		assert.Equal(t, want, permissions.reads(disks), roles)
	}
}
