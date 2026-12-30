package cloudcost

import (
	"slices"
	"strings"

	"gorm.io/gorm"

	"obzly/internal/features/cloudstaging"
	"obzly/internal/synthetics/spec"
)

// ec2Service is what an AWS FOCUS export calls the services Cost Explorer splits in two.
const ec2Service = "Amazon Elastic Compute Cloud"

var ec2APIServices = []string{"Amazon Elastic Compute Cloud - Compute", "EC2 - Other"}

const subscriptionPrefix = "/subscriptions/"

// serviceName gives a billing API's service the export's name when the connection has an export
// too: one service must not change its name on the day the export ends.
func serviceName(provider, source, service string, viaExport bool) string {
	if provider == spec.ProviderAWS && source == spec.CostSourceAPI && viaExport &&
		slices.Contains(ec2APIServices, service) {
		return ec2Service
	}
	return service
}

// regionName is an Azure region as FOCUS writes it: lowercase, no spaces.
func regionName(provider, region string) string {
	if provider != spec.ProviderAzure {
		return region
	}
	return strings.ReplaceAll(strings.ToLower(region), " ", "")
}

// subAccountName is an Azure subscription as its ID, with or without the path in front.
func subAccountName(provider, account string) string {
	if provider != spec.ProviderAzure || len(account) < len(subscriptionPrefix) ||
		!strings.EqualFold(account[:len(subscriptionPrefix)], subscriptionPrefix) {
		return account
	}
	return strings.Trim(account[len(subscriptionPrefix):], "/")
}

// renameAPIRows applies the names to the connection's API rows stored before.
func renameAPIRows(tx *gorm.DB, batch cloudstaging.Batch, provider string, viaExport bool) error {
	if provider == spec.ProviderAzure {
		return tx.Exec(`UPDATE cloud_cost_daily SET region = lower(replace(region, ' ', '')),
				sub_account = trim(both '/' from regexp_replace(sub_account, '^/subscriptions/', '', 'i'))
			WHERE project_id = ? AND connection_id = ? AND source = 'api'
				AND (region <> lower(replace(region, ' ', '')) OR sub_account ILIKE '/subscriptions/%')`,
			batch.ProjectID, batch.ConnectionID).Error
	}
	if !viaExport {
		return nil
	}
	return tx.Exec(`UPDATE cloud_cost_daily SET service = ? WHERE project_id = ? AND connection_id = ?
		AND source = 'api' AND service IN ?`, ec2Service, batch.ProjectID, batch.ConnectionID, ec2APIServices).Error
}

// withStoredNames adds the names values are stored under now, for budgets and filters saved with
// the names from before.
func withStoredNames(dimension string, values []string) []string {
	out := slices.Clone(values)
	for _, value := range values {
		stored := value
		switch dimension {
		case DimService:
			stored = serviceName(spec.ProviderAWS, spec.CostSourceAPI, value, true)
		case DimRegion:
			stored = regionName(spec.ProviderAzure, value)
		case DimAccount:
			stored = subAccountName(spec.ProviderAzure, value)
		}
		if !slices.Contains(out, stored) {
			out = append(out, stored)
		}
	}
	return out
}
