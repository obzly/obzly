package discovery

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"obzly/internal/synthetics/spec"
)

const (
	payerAccount  = "123456789012"
	memberAccount = "210987654321"
	lockedAccount = "111122223333"
)

func Test_CollectAdvice_AWSOrganization_MemberWithoutTheRole_IsUnreadNotEmpty_AndReadAgain(t *testing.T) {
	isolateAWS(t)
	fake := &fakeAdviceOrg{denied: map[string]bool{lockedAccount: true},
		inner: &fakeAdviceAWS{t: t, calls: map[string]int{}, enrolled: true}}
	server := httptest.NewServer(fake)
	defer server.Close()
	connection := awsAdviceConnection(spec.CostScopeBilling)
	connection.Scope = "organization"

	result := CollectAdvice(context.Background(), connection, Options{AWSEndpoint: server.URL}, costNow)

	sections := sectionsOf(result.Batch.Sections)
	for _, name := range []string{spec.AdviceRightsizing, spec.AdviceChecks} {
		assert.Equal(t, spec.AdviceNeedsPermission, sections[name].State, name)
		assert.Contains(t, sections[name].Reason, lockedAccount)
	}
	assert.True(t, result.Batch.Scoped)
	assert.ElementsMatch(t, []spec.AdviceRead{
		{Section: spec.AdviceRightsizing, Account: payerAccount, Regions: []string{"eu-west-1"}},
		{Section: spec.AdviceChecks, Account: payerAccount, Regions: []string{"eu-west-1"}},
		{Section: spec.AdviceRightsizing, Account: memberAccount, Regions: []string{"eu-west-1"}},
		{Section: spec.AdviceChecks, Account: memberAccount, Regions: []string{"eu-west-1"}},
	}, result.Batch.Read, "only what was read replaces what the Site has")
	assert.True(t, spec.StillCovered(result.Batch.Accounts, lockedAccount, "eu-west-1"), "unreadable isn't gone")
	assert.False(t, spec.StillCovered(result.Batch.Accounts, "444455556666", "eu-west-1"))
	require.NotNil(t, result.Retry)
	assert.Equal(t, []string{spec.AdviceRightsizing, spec.AdviceChecks}, result.Retry.Sections)
	assert.Equal(t, []string{lockedAccount}, result.Retry.Accounts)

	fake.denied = nil
	paid := fake.inner.ceCalls()
	again := RetryAdvice(context.Background(), connection, Options{AWSEndpoint: server.URL}, *result.Retry, costNow)

	assert.Equal(t, paid, fake.inner.ceCalls(), "a retry makes no paid call")
	assert.Nil(t, again.Retry)
	assert.Empty(t, again.Batch.Sections)
	assert.Empty(t, again.Batch.Accounts, "a retry doesn't know every account")
	assert.Equal(t, spec.AdviceOK, sectionsOf(again.Batch.Retried)[spec.AdviceChecks].State)
	require.Len(t, again.Batch.Read, 2)
	for _, read := range again.Batch.Read {
		assert.Equal(t, lockedAccount, read.Account)
	}
}

func Test_CollectAdvice_AWS_CutOffAfterThePaidCalls_KeepsWhatTheyAnswered(t *testing.T) {
	for name, cutOffAt := range map[string]string{"free part": "DescribeVolumes", "paid part": "planner"} {
		t.Run(name, func(t *testing.T) {
			isolateAWS(t)
			fake := &fakeAdviceAWS{t: t, calls: map[string]int{}, enrolled: true}
			ctx, cancel := context.WithCancel(context.Background())
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				r.Body = io.NopCloser(bytes.NewReader(body))
				planner := strings.HasSuffix(r.Header.Get("X-Amz-Target"), ".GetReservationPurchaseRecommendation")
				if strings.Contains(string(body), "Action="+cutOffAt) || planner && cutOffAt == "planner" {
					cancel()
				}
				fake.ServeHTTP(w, r)
			}))
			defer server.Close()

			result := CollectAdvice(ctx, awsAdviceConnection(spec.CostScopeAccount),
				Options{AWSEndpoint: server.URL}, costNow)

			sections := sectionsOf(result.Batch.Sections)
			assert.Equal(t, spec.AdviceOK, sections[spec.AdviceCommitments].State)
			assert.Equal(t, spec.AdviceError, sections[spec.AdviceChecks].State)
			require.NotNil(t, result.Retry)
			assert.Equal(t, []string{spec.AdviceRightsizing, spec.AdviceChecks}, result.Retry.Sections)
			assert.Equal(t, cutOffAt != "planner", result.PaidPartRead())
			if cutOffAt != "planner" {
				assert.Equal(t, spec.AdviceOK, sections[spec.AdvicePlanner].State)
				assert.Greater(t, result.Requests, 69)
			}
		})
	}
}

func Test_CollectAdvice_AWSRegionsNotListed_IsAnError_AndNoRegionCountsAsGone(t *testing.T) {
	isolateAWS(t)
	fake := &fakeAdviceOrg{failRegions: true, inner: &fakeAdviceAWS{t: t, calls: map[string]int{}, enrolled: true}}
	server := httptest.NewServer(fake)
	defer server.Close()
	connection := awsAdviceConnection(spec.CostScopeAccount)
	connection.Regions = nil

	result := CollectAdvice(context.Background(), connection, Options{AWSEndpoint: server.URL}, costNow)

	sections := sectionsOf(result.Batch.Sections)
	assert.NotEqual(t, spec.AdviceOK, sections[spec.AdviceRightsizing].State)
	assert.NotEqual(t, spec.AdviceOK, sections[spec.AdviceChecks].State)
	assert.True(t, spec.StillCovered(result.Batch.Accounts, payerAccount, "ap-south-1"))
	require.NotNil(t, result.Retry)
	assert.Contains(t, result.Retry.Sections, spec.AdviceChecks)
}

func Test_CollectAdvice_AzureManagementGroup_AddsUpTheSubscriptions(t *testing.T) {
	fake := &fakeAdviceAzure{t: t, currency: map[string]string{}}
	result := fake.collect(t)

	options := map[string]spec.PurchaseOption{}
	for _, option := range result.Batch.Options {
		options[optionKey(option)] = option
	}
	require.Len(t, result.Batch.Options, 24, "one row per type, term, payment and look-back, not one per subscription")
	monthly, upfront := options["azure_reservation|1y|monthly|030"], options["azure_reservation|1y|upfront|030"]
	assert.Equal(t, monthlyFrom(360_000_000, 30), monthly.MonthlySavingsMicros, "120 + 240")
	assert.Equal(t, monthlyFrom(900_000_000, 30), monthly.OnDemandMonthlyMicros)
	assert.InDelta(t, 40, monthly.SavingsPercent, 0.01)
	require.Len(t, monthly.Lines, 2)
	assert.Equal(t, "sub-b", monthly.Lines[0].Account, "the largest first")
	assert.Equal(t, monthly.MonthlySavingsMicros, upfront.MonthlySavingsMicros)
	assert.Zero(t, upfront.MonthlyRecurringMicros)
	assert.Positive(t, upfront.UpfrontMicros)
	assert.Positive(t, upfront.BreakEvenMonths)
	plan := options["azure_sp|1y|monthly|030"]
	assert.Equal(t, int64(1_500_000), plan.HourlyCommitmentMicros, "0.5 + 1.0 an hour")
	assert.Equal(t, monthlyFrom(180_000_000, 30), plan.MonthlySavingsMicros)
	assert.Equal(t, "1.50 an hour", plan.Commitment)
	for _, filter := range fake.planFilters {
		assert.Contains(t, filter, "properties/scope eq 'Single'", "the default answers for the whole billing scope")
	}
}

func Test_CollectAdvice_AzureManagementGroup_DoesntAddUpDifferentCurrencies(t *testing.T) {
	fake := &fakeAdviceAzure{t: t, currency: map[string]string{"sub-a": "USD"}}
	for _, option := range fake.collect(t).Batch.Options {
		if option.Type == spec.CommitAzureReserve && option.LookbackDays == 30 && option.Term == spec.Term1Year {
			assert.Equal(t, "EUR", option.Currency)
			assert.Equal(t, monthlyFrom(240_000_000, 30), option.MonthlySavingsMicros)
			assert.Contains(t, option.Reason, "Only the subscriptions billed in EUR")
		}
	}
}

func Test_CollectAdvice_AzureManagementGroup_ASubscriptionThatFails_GivesNoHalfTotal(t *testing.T) {
	fake := &fakeAdviceAzure{t: t, currency: map[string]string{}, denied: "sub-b"}
	result := fake.collect(t)

	assert.Equal(t, spec.AdviceNeedsPermission, sectionsOf(result.Batch.Sections)[spec.AdvicePlanner].State)
	for _, option := range result.Batch.Options {
		assert.NotEqual(t, spec.CommitAzureReserve, option.Type)
	}
	assert.Empty(t, result.Batch.Accounts, "Resource Graph hides what it can't read, so nothing is surely gone")
	require.NotNil(t, result.Retry)
	assert.Contains(t, result.Retry.Sections, spec.AdvicePlanner)
}

func sectionsOf(list []spec.AdviceSection) map[string]spec.AdviceSection {
	sections := map[string]spec.AdviceSection{}
	for _, section := range list {
		sections[section.Section] = section
	}
	return sections
}

// fakeAdviceOrg puts an Organization of three accounts in front of fakeAdviceAWS.
type fakeAdviceOrg struct {
	inner       *fakeAdviceAWS
	denied      map[string]bool
	failRegions bool
}

func (f *fakeAdviceOrg) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-Amz-Target") == "AWSOrganizationsV20161128.ListAccounts" {
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		fmt.Fprintf(
			w,
			`{"Accounts":[{"Id":%q,"Status":"ACTIVE"},{"Id":%q,"Status":"ACTIVE"},{"Id":%q,"Status":"ACTIVE"}]}`,
			payerAccount,
			memberAccount,
			lockedAccount,
		)
		return
	}
	body, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(body))
	form, _ := url.ParseQuery(string(body))
	account := payerAccount
	if match := credentialAccount.FindStringSubmatch(r.Header.Get("Authorization")); match != nil {
		account = match[1]
	}
	switch form.Get("Action") {
	case "AssumeRole":
		target := strings.Split(form.Get("RoleArn"), ":")[4]
		w.Header().Set("Content-Type", "text/xml")
		if f.denied[target] {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `<ErrorResponse><Error><Type>Sender</Type><Code>AccessDenied</Code>
				<Message>not authorized</Message></Error><RequestId>1</RequestId></ErrorResponse>`)
			return
		}
		fmt.Fprintf(w, `<AssumeRoleResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><AssumeRoleResult>
			<Credentials><AccessKeyId>ASIA%[1]s</AccessKeyId><SecretAccessKey>assumed</SecretAccessKey>
			<SessionToken>session</SessionToken><Expiration>2099-01-01T00:00:00Z</Expiration></Credentials>
			<AssumedRoleUser><Arn>arn:aws:sts::%[1]s:assumed-role/obzly-readonly/obzly-probe</Arn>
			<AssumedRoleId>AROA:obzly-probe</AssumedRoleId></AssumedRoleUser></AssumeRoleResult>
			<ResponseMetadata><RequestId>1</RequestId></ResponseMetadata></AssumeRoleResponse>`, target)
	case "GetCallerIdentity":
		w.Header().Set("Content-Type", "text/xml")
		fmt.Fprintf(w, `<GetCallerIdentityResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/">
			<GetCallerIdentityResult><Arn>arn:aws:sts::%[1]s:assumed-role/obzly-readonly/obzly-probe</Arn>
			<UserId>AROA:obzly-probe</UserId><Account>%[1]s</Account></GetCallerIdentityResult>
			<ResponseMetadata><RequestId>1</RequestId></ResponseMetadata></GetCallerIdentityResponse>`, account)
	case "DescribeRegions":
		if !f.failRegions {
			f.inner.t.Error("the regions are set on the connection")
		}
		w.Header().Set("Content-Type", "text/xml")
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `<Response><Errors><Error><Code>UnauthorizedOperation</Code><Message>denied</Message></Error>
			</Errors><RequestID>1</RequestID></Response>`)
	default:
		f.inner.ServeHTTP(w, r)
	}
}

// fakeAdviceAzure is a management group of two subscriptions; sub-b uses twice what sub-a does.
type fakeAdviceAzure struct {
	t           *testing.T
	currency    map[string]string
	denied      string
	planFilters []string
}

func (f *fakeAdviceAzure) collect(t *testing.T) AdviceResult {
	t.Helper()
	imds := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"access_token":"arm-token"}`))
	}))
	defer imds.Close()
	management := httptest.NewServer(f)
	defer management.Close()
	return CollectAdvice(context.Background(), spec.CloudConnection{ID: "conn-az", Name: "Fabrikam",
		Provider: spec.ProviderAzure, Scope: "management_group", ScopeID: "fabrikam-group", Access: spec.AccessProbe,
		TenantID: "11111111-1111-1111-1111-111111111111", Uses: []string{spec.UseCost, spec.UseInventory},
		Cost: &spec.CostSettings{Source: spec.CostSourceAPI, Scope: spec.CostScopeAccount}},
		Options{AzureIMDS: imds.URL, AzureManagement: management.URL}, costNow)
}

func (f *fakeAdviceAzure) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if refusedGetBody(w, r) {
		return
	}
	parts := strings.Split(r.URL.Path, "/")
	subscription := parts[min(2, len(parts)-1)]
	currency, times := orDefault(f.currency[subscription], "EUR"), 1.0
	if subscription == "sub-b" {
		times = 2
	}
	filter := r.URL.Query().Get("$filter")
	month := strings.Contains(filter, "Last30Days") && strings.Contains(filter, "P1Y")
	switch {
	case strings.HasSuffix(r.URL.Path, "/Microsoft.ResourceGraph/resources"):
		var query struct {
			Query string `json:"query"`
		}
		_ = json.NewDecoder(r.Body).Decode(&query)
		if strings.Contains(query.Query, "resourcecontainers") {
			fmt.Fprint(w, `{"data":[{"subscriptionId":"sub-a","name":"A"},{"subscriptionId":"sub-b","name":"B"}]}`)
			return
		}
		fmt.Fprint(w, `{"data":[]}`)
	case strings.HasSuffix(r.URL.Path, "/Microsoft.Consumption/reservationRecommendations"):
		if subscription == f.denied {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"error":{"code":"AuthorizationFailed","message":"no access"}}`)
			return
		}
		if !month {
			fmt.Fprint(w, `{"value":[]}`)
			return
		}
		fmt.Fprintf(w, `{"value":[{"location":"westeurope","sku":"Standard_D4s_v5","properties":{
			"recommendedQuantity":2,"costWithNoReservedInstances":{"currency":%[1]q,"value":%[2]f},
			"totalCostWithReservedInstances":{"currency":%[1]q,"value":%[3]f},"netSavings":{"currency":%[1]q,"value":%[4]f}}}]}`,
			currency, 300*times, 180*times, 120*times)
	case strings.HasSuffix(r.URL.Path, "/Microsoft.CostManagement/benefitRecommendations"):
		f.planFilters = append(f.planFilters, filter)
		if !month {
			fmt.Fprint(w, `{"value":[]}`)
			return
		}
		fmt.Fprintf(w, `{"value":[{"properties":{"currencyCode":%q,"costWithoutBenefit":%f,"recommendationDetails":{
			"commitmentAmount":%f,"savingsAmount":%f,"coveragePercentage":80,"averageUtilizationPercentage":95}}}]}`,
			currency, 600*times, 0.5*times, 60*times)
	default:
		fmt.Fprint(w, `{"value":[]}`)
	}
}

func Test_AzurePurchase_ACurrencyWithoutSavings_IsNotMentioned(t *testing.T) {
	purchases := azurePurchases{}
	purchases.in("EUR").savings = 100_000_000
	purchases.in("USD").savings = 0

	option, _ := purchases.option(spec.CommitAzureReserve, spec.Term1Year, 30)

	assert.Equal(t, "EUR", option.Currency)
	assert.Empty(t, option.Reason)
}

// refusedGetBody answers a GET that has a body like Azure does: with a 400.
func refusedGetBody(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodGet || r.ContentLength == 0 {
		return false
	}
	w.WriteHeader(http.StatusBadRequest)
	fmt.Fprint(w, `{"error":{"code":"BadRequest","message":"a GET has no body"}}`)
	return true
}
