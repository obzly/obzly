# Cloud connection templates

Read-only access for Obzly's cloud inventory (and, later, cost and posture),
as described in `docs/INFRASTRUCTURE.md` → "Cloud connections". The
connection wizard (Infrastructure → Cloud connections → Add connection)
generates these with every value filled in; use the files here when you
deploy through your own pipeline.

| File | What it creates |
| --- | --- |
| `aws/obzly-readonly-role.yaml` | CloudFormation: a read-only IAM role the probe assumes with an external ID, or through the control plane as an OIDC issuer. Deploy as a StackSet for a whole Organization. |
| `azure/obzly-reader.bicep` | Subscription-scope Bicep: Reader (and optionally Cost Management Reader, Security Reader) for the probe's managed identity, or for a new identity created by `obzly-identity.bicep`. |
| `azure/obzly-identity.bicep` | A user-assigned identity with a federated credential (no secret), trusting your cluster's service account or the control plane. |

On AWS, inventory gets exactly the read calls the probe makes (listed in the
template's `inventory` statement and in `docs/INFRASTRUCTURE.md`), not the
broader `ViewOnlyAccess`; a stack deployed before v1.2.5 keeps `ViewOnlyAccess`
until you update it with this template.

Nothing here lets Obzly change a resource, read objects in buckets (apart from
the billing export's prefix when cost reads an export; the AWS template refuses
an empty `ExportPrefix`), read rows in databases, or read secret values from
Secrets Manager, Key Vault or KMS. Obzly stores only identifiers (account or
subscription ID, role ARN or client ID, external ID), never keys.

The read-only roles do return resource configuration, and configuration can
carry secrets someone put there: on AWS, inventory's `lambda:ListFunctions`
returns Lambda environment variables, and `SecurityAudit` (posture) can read
things such as EC2 user data, ECS task definitions and CloudFormation
parameters; Azure `Reader` sees resource properties the same way. Keep secrets out of configuration (use
Secrets Manager or Key Vault references), and treat the probe and its token as
able to read it.
