package discovery

import (
	"context"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
	"github.com/aws/aws-sdk-go-v2/service/autoscaling"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	elbv2 "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/organizations"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"obzly/internal/synthetics/spec"
)

// awsCallRecorder notes the IAM action of every SDK call the probe sends and
// answers the ones fakeAWS doesn't know with a refusal (still recorded).
type awsCallRecorder struct {
	t       *testing.T
	next    http.RoundTripper
	mu      sync.Mutex
	actions map[string]bool
}

const (
	awsRoleTemplate  = "../../../../deploy/cloud/aws/obzly-readonly-role.yaml"
	frontendPolicies = "../../../../frontend/src/features/infrastructure/lib/cloudTemplates.ts"
)

// awsIAMPrefixes maps SDK service IDs to IAM action prefixes.
var awsIAMPrefixes = map[string]string{
	ec2.ServiceID: "ec2", elbv2.ServiceID: "elasticloadbalancing", eks.ServiceID: "eks", rds.ServiceID: "rds",
	autoscaling.ServiceID: "autoscaling", lambda.ServiceID: "lambda", s3.ServiceID: "s3",
	organizations.ServiceID: "organizations", sts.ServiceID: "sts",
}

// awsIAMNames are the operations whose IAM action has another name.
var awsIAMNames = map[string]string{"s3:ListBuckets": "s3:ListAllMyBuckets"}

// fakeAWSAnswers are the operations fakeAWS answers itself.
var fakeAWSAnswers = map[string]bool{
	"AssumeRole": true, "GetCallerIdentity": true, "ListAccounts": true, "DescribeInstances": true,
	"DescribeInstanceStatus": true, "DescribeLoadBalancers": true, "DescribeTargetGroups": true,
	"DescribeTargetHealth": true,
}

var actionLiteral = regexp.MustCompile(`"([a-z0-9-]+:[A-Z][A-Za-z0-9]+)`)

// The role template grants inventory exactly what discovery and health scans call, so it can't
// fall behind the code (a call it lacks) or grant more than the code needs.
func Test_AWSInventoryPolicy_GrantsExactlyTheCallsDiscoveryAndHealthMake(t *testing.T) {
	isolateAWS(t)
	fake := newFakeAWS(t, []string{"123456789012", "210987654321"})
	fake.loadBalancer = "arn:aws:elasticloadbalancing:ap-south-1:123456789012:loadbalancer/app/web/1"
	server := httptest.NewServer(fake)
	defer server.Close()
	recorder := &awsCallRecorder{t: t, next: http.DefaultTransport, actions: map[string]bool{}}
	options := Options{AWSEndpoint: server.URL, HTTP: &http.Client{Transport: recorder}}

	connection := awsConnection()
	connection.Scope, connection.Regions, connection.ResourceTypes = "organization", nil, nil
	Discover(context.Background(), connection, options)
	known := []Resource{
		{Provider: spec.ProviderAWS, AccountID: "123456789012", Region: "us-east-1", Type: "aws_ec2_instance",
			ID: "i-123456789012", State: "running"},
		{Provider: spec.ProviderAWS, AccountID: "123456789012", Region: "us-east-1", Type: "aws_load_balancer",
			ID: fake.loadBalancer, State: "active"},
	}
	CheckHealth(context.Background(), connection, known, options)

	called := map[string]bool{}
	for action := range recorder.actions {
		// sts: the probe signs in with the trust policy, not this policy.
		if !strings.HasPrefix(action, "sts:") {
			called[action] = true
		}
	}
	require.Contains(t, called, "eks:DescribeCluster", "the fake reached every call")
	granted := awsTemplateActions(t, "inventory", "organization")
	require.Equal(t, slices.Sorted(maps.Keys(called)), granted,
		"obzly-readonly-role.yaml's inventory statement must list exactly the calls the probe makes")

	for _, file := range []string{"aws.go", "health_aws.go"} {
		source, err := os.ReadFile(file)
		require.NoError(t, err)
		for _, match := range actionLiteral.FindAllStringSubmatch(string(source), -1) {
			if !strings.HasPrefix(match[1], "sts:") {
				require.Contains(t, granted, match[1], "%s names a call the role doesn't grant", file)
			}
		}
	}

	inventory := awsTemplateActions(t, "inventory")
	require.Equal(t, inventory, frontendActions(t, "AWS_INVENTORY_ACTIONS"),
		"the wizard's AWS_INVENTORY_ACTIONS must match the template's inventory statement")
	require.Equal(t, awsTemplateActions(t, "organization"), frontendActions(t, "AWS_ORGANIZATION_ACTIONS"))
}

func (r *awsCallRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	service := awsmiddleware.GetServiceID(req.Context())
	operation := awsmiddleware.GetOperationName(req.Context())
	prefix, ok := awsIAMPrefixes[service]
	if !ok {
		r.t.Errorf("map the SDK service %q to its IAM prefix in awsIAMPrefixes", service)
	}
	action := prefix + ":" + operation
	if renamed, ok := awsIAMNames[action]; ok {
		action = renamed
	}
	r.mu.Lock()
	r.actions[action] = true
	r.mu.Unlock()
	switch {
	case fakeAWSAnswers[operation]:
		return r.next.RoundTrip(req)
	case action == "eks:ListClusters":
		return awsTestResponse(req, http.StatusOK, "application/json", `{"clusters":["web"]}`), nil
	default:
		return awsTestResponse(req, http.StatusForbidden, "text/xml", `<ErrorResponse><Error><Type>Sender</Type>
			<Code>AccessDenied</Code><Message>not authorized</Message></Error><RequestId>1</RequestId></ErrorResponse>`), nil
	}
}

func awsTestResponse(req *http.Request, status int, contentType, body string) *http.Response {
	return &http.Response{
		StatusCode: status, Status: http.StatusText(status), Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: http.Header{"Content-Type": {contentType}}, Body: io.NopCloser(strings.NewReader(body)),
		ContentLength: int64(len(body)), Request: req,
	}
}

// awsTemplateActions are the sorted actions of the role template's statements with these Sids.
func awsTemplateActions(t *testing.T, sids ...string) []string {
	source, err := os.ReadFile(awsRoleTemplate)
	require.NoError(t, err)
	var root yaml.Node
	require.NoError(t, yaml.Unmarshal(source, &root))
	actions := map[string]bool{}
	var walk func(node *yaml.Node)
	walk = func(node *yaml.Node) {
		if node.Kind == yaml.MappingNode {
			values := map[string]*yaml.Node{}
			for i := 0; i+1 < len(node.Content); i += 2 {
				values[node.Content[i].Value] = node.Content[i+1]
			}
			if sid, ok := values["Sid"]; ok && slices.Contains(sids, sid.Value) && values["Action"] != nil {
				if values["Action"].Kind == yaml.ScalarNode {
					actions[values["Action"].Value] = true
				}
				for _, action := range values["Action"].Content {
					actions[action.Value] = true
				}
			}
		}
		for _, child := range node.Content {
			walk(child)
		}
	}
	walk(&root)
	require.NotEmpty(t, actions, "no statement %v in the role template", sids)
	return slices.Sorted(maps.Keys(actions))
}

// frontendActions are the sorted strings of an exported array in the wizard's cloudTemplates.ts.
func frontendActions(t *testing.T, name string) []string {
	source, err := os.ReadFile(frontendPolicies)
	require.NoError(t, err)
	block := regexp.MustCompile(`(?s)export const ` + name + ` = \[(.*?)\];`).FindStringSubmatch(string(source))
	require.NotNil(t, block, "%s not found in cloudTemplates.ts", name)
	var actions []string
	for _, match := range regexp.MustCompile(`'([^']+)'`).FindAllStringSubmatch(block[1], -1) {
		actions = append(actions, match[1])
	}
	slices.Sort(actions)
	return actions
}
