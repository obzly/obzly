package webanalytics

import (
	"fmt"
	"testing"
	"time"

	logs_core "obzly/internal/features/logs/core"
	logs_parquetstore "obzly/internal/features/logs/parquetstore"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// One 5-minute live slice of a Site with 7 million lines an hour (583,000
// lines): a quarter of them access logs (fields, text and JSON), the rest
// host and application logs, with an API pod's search caps.
func Benchmark_ScanSlice_FiveMinutesOfABusySite(b *testing.B) {
	repository, err := logs_parquetstore.New(b.TempDir(),
		logs_parquetstore.WithQuerierMemoryLimit("256MB"), logs_parquetstore.WithQuerierThreads(2))
	require.NoError(b, err)
	projectID := uuid.New()
	from := time.Now().UTC().Truncate(time.Hour).Add(-3 * time.Hour)
	const batches, perBatch = 10, 58_300
	for batch := range batches {
		items := make([]*logs_core.LogItem, 0, perBatch)
		for n := range perBatch {
			i := batch*perBatch + n
			item := benchmarkLine(i, from.Add(time.Duration(i)*(5*time.Minute/(batches*perBatch))))
			item.ProjectID = projectID
			items = append(items, item)
		}
		require.NoError(b, repository.StoreLogsBatch(map[uuid.UUID][]*logs_core.LogItem{projectID: items}))
		require.NoError(b, repository.ForceFlush())
	}
	request := scanRequest{projectID: projectID, from: from, to: from.Add(5 * time.Minute), keysFrom: from,
		bucket: time.Hour, timeout: time.Minute,
		options: scanOptions{ipMode: ipModeTruncate, excludeBots: true, staticExtensions: defaultStaticExtensions}}

	for b.Loop() {
		result, err := scanSlice(repository, request)
		require.NoError(b, err)
		require.NotEmpty(b, result.totals)
	}
}

func benchmarkLine(i int, at time.Time) *logs_core.LogItem {
	client := fmt.Sprintf("198.51.%d.%d", i%100, i%251)
	path := fmt.Sprintf("/catalog/%d/reviews?page=%d", i%5000, i%9)
	pod := map[string]any{
		"k8s_cluster_name": "prd", "k8s_namespace_name": "shop", "k8s_deployment_name": fmt.Sprintf("app-%d", i%30),
		"k8s_pod_name": fmt.Sprintf("app-%d-%d", i%30, i%7), "k8s_node_name": fmt.Sprintf("node-%d", i%13),
		"service_name": fmt.Sprintf("app-%d", i%30), "stream": "stdout",
	}
	switch {
	case i%20 < 2:
		return accessLog(at, "", map[string]any{"service_name": "nginx", "host_name": "web-1", "remote_addr": client,
			"method": "GET", "path": path, "protocol": "HTTP/1.1", "status": "200", "body_bytes_sent": "512",
			"referer": "https://www.example.com/", "user_agent": chromeUA})
	case i%20 < 4:
		return accessLog(at, fmt.Sprintf(`%s - - [18/Nov/2026:10:00:00 +0000] "GET %s HTTP/1.1" 200 1024 `+
			`"https://www.example.com/" "%s" 512 0.012 [shop-web-80] [] 10.0.0.1:80 1024 0.01 200 %s`, client, path,
			chromeUA, uuid.NewString()), map[string]any{"k8s_cluster_name": "prd", "k8s_namespace_name": "ingress-nginx",
			"k8s_daemonset_name": "ingress-nginx-controller"})
	case i%20 == 4:
		return accessLog(at, fmt.Sprintf(`{"level":"info","status":201,"method":"POST","path":"/api/v1/items/%d",`+
			`"remote_addr":"%s","duration_ms":12}`, i, client), pod)
	case i%20 < 10:
		return accessLog(at, fmt.Sprintf(`{"level":"info","ts":"2026-11-18T10:00:00Z","msg":"job %d done","queue":"q-%d",`+
			`"trace_id":"%s","attempt":%d}`, i, i%40, uuid.NewString(), i%3), pod)
	default:
		return accessLog(at, fmt.Sprintf("2026-11-18 10:00:00 INFO [worker-%d] order %d accepted for customer %d in "+
			"%d ms; next poll in 5 s; request %s", i%12, i, i%9000, i%997, uuid.NewString()), pod)
	}
}
