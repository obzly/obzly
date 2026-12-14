package webanalytics

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_KindOf_WhenSourceIsALoadBalancer_NamesItFromItsService(t *testing.T) {
	for _, test := range []struct {
		identity sourceIdentity
		want     string
	}{
		{sourceIdentity{Name: "contoso-web", Service: "aws-alb"}, "AWS ALB"},
		{sourceIdentity{Name: "contoso-nginx", Service: "aws-alb"}, "AWS ALB"},
		{sourceIdentity{Name: "contoso-apache-backups", Service: "aws-s3-access"}, "AWS S3"},
		{sourceIdentity{Name: "contoso-web", Service: "nginx"}, "Nginx"},
		{sourceIdentity{Name: "contoso-web", Service: "checkout"}, "Custom (OTLP)"},
	} {
		identity, err := json.Marshal(test.identity)
		require.NoError(t, err)
		assert.Equal(t, test.want, kindOf(&Source{Identity: identity}, "OTel names"), test.identity)
	}
}
