// Package storetest runs object storage tests against every provider: always
// mem://, and the GCS and Azure emulators (fake-gcs-server, Azurite) that
// OBZLY_TEST_GCS_ENDPOINT and OBZLY_TEST_AZURE_ENDPOINT name.
// docker-compose.yml.example starts both.
package storetest

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	_ "gocloud.dev/blob/azureblob" // azblob://
	_ "gocloud.dev/blob/gcsblob"   // gs://
	_ "gocloud.dev/blob/memblob"   // mem://
)

const (
	gcsEndpointEnv   = "OBZLY_TEST_GCS_ENDPOINT"
	azureEndpointEnv = "OBZLY_TEST_AZURE_ENDPOINT"
	// Azurite's public development account, the same in every install.
	azuriteAccount = "devstoreaccount1"
	azuriteKey     = "Eby8vdM02xNOcqFlqUwJPLlmEtlCDXJ1OUzFT50uSRZ6IFsuFq2UVErCz4I6tq/K1SZFPTOtr/KBHBeksoGMGw=="
)

// Each runs test once per provider with the URL of a new, empty bucket.
func Each(t *testing.T, test func(t *testing.T, bucketURL string)) {
	t.Helper()
	t.Run("mem", func(t *testing.T) { test(t, "mem://") })
	t.Run("gcs", func(t *testing.T) { test(t, GCS(t)) })
	t.Run("azure", func(t *testing.T) { test(t, Azure(t)) })
}

// GCS is a new bucket's URL on fake-gcs-server; skips without one.
func GCS(t *testing.T) string {
	t.Helper()
	endpoint := os.Getenv(gcsEndpointEnv) // localhost:4443
	if endpoint == "" {
		t.Skip(gcsEndpointEnv + " not set")
	}
	name := "obzly-test-" + uuid.NewString()
	request, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		"http://"+endpoint+"/storage/v1/b?project=obzly-test", strings.NewReader(fmt.Sprintf(`{"name":%q}`, name)))
	require.NoError(t, err)
	request.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	defer func() { _ = response.Body.Close() }()
	require.Equal(t, http.StatusOK, response.StatusCode)
	UseGCSEndpoint(t, endpoint)
	return "gs://" + name
}

// UseGCSEndpoint sends gs:// requests to endpoint (host:port, plain HTTP) for
// the rest of the test.
func UseGCSEndpoint(t *testing.T, endpoint string) {
	t.Helper()
	t.Setenv("STORAGE_EMULATOR_HOST", endpoint)
}

// Azure is a new container's URL on Azurite; skips without one.
func Azure(t *testing.T) string {
	t.Helper()
	endpoint := os.Getenv(azureEndpointEnv) // localhost:10000
	if endpoint == "" {
		t.Skip(azureEndpointEnv + " not set")
	}
	credential, err := azblob.NewSharedKeyCredential(azuriteAccount, azuriteKey)
	require.NoError(t, err)
	client, err := azblob.NewClientWithSharedKeyCredential("http://"+endpoint+"/"+azuriteAccount, credential, nil)
	require.NoError(t, err)
	name := "obzly-test-" + uuid.NewString()
	_, err = client.CreateContainer(context.Background(), name, nil)
	require.NoError(t, err)
	return AzureURL(t, endpoint, name)
}

// AzureURL is container's URL on an emulator at endpoint (host:port).
func AzureURL(t *testing.T, endpoint, container string) string {
	t.Helper()
	// The driver keeps the first credentials it sees for the process's life.
	t.Setenv("AZURE_STORAGE_ACCOUNT", azuriteAccount)
	t.Setenv("AZURE_STORAGE_KEY", azuriteKey)
	return fmt.Sprintf("azblob://%s?protocol=http&localemu=true&domain=%s", container, endpoint)
}
