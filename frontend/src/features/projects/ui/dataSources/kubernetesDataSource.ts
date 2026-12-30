import { type TaintedNodes, buildKubernetesOtelConfig } from '../kubernetesOtelConfig';
import { DEFAULT_DISK_QUEUE_GIB } from './otelCollectorCommon';
import type { DataSourceDefinition } from './types';

// Opening a queue takes about 10 MiB of memory per GiB, for each signal, out of
// the collector's 512 MiB.
const MAX_DISK_QUEUE_GIB = 5;

/** The disk queue field's size, or undefined when it isn't a usable number. */
function diskQueueGiB(value: string | undefined): number | undefined {
  const size = Number((value ?? '').trim() || DEFAULT_DISK_QUEUE_GIB);
  return size >= 0.1 && size <= MAX_DISK_QUEUE_GIB ? size : undefined;
}

export const kubernetesDataSource: DataSourceDefinition = {
  id: 'kubernetes',
  name: 'Kubernetes',
  category: 'Infrastructure',
  description: 'DaemonSet collector: container logs, node metrics, and OTLP from your apps.',
  fields: [
    {
      key: 'namespace',
      label: 'Kubernetes namespace',
      defaultValue: 'obzly-otel',
    },
    {
      key: 'clusterName',
      label: 'Cluster name (optional)',
      defaultValue: '',
      placeholder: 'e.g. prod-eks-01',
      helpText:
        'Tagged onto every log/metric as k8s.cluster.name. Nothing in a cluster can report ' +
        'its own name automatically, so this is only set if you provide it. Set it when one ' +
        'project has several clusters: Infrastructure tells clusters apart by it.',
    },
    {
      key: 'excludeNamespaces',
      label: 'Exclude namespaces (optional)',
      defaultValue: '',
      placeholder: 'e.g. kube-system, kube-node-lease, monitoring-*',
      helpText:
        'Logs and pod metrics from these namespaces are not collected. Comma-separated, ' +
        'wildcards (* ?) allowed.',
    },
    {
      key: 'includeNamespaces',
      label: 'Only these namespaces (optional)',
      defaultValue: '',
      placeholder: 'e.g. prod-*, checkout (blank = all namespaces)',
      helpText:
        'If set, only these namespaces are collected (minus any excluded above). Node-level ' +
        'metrics are always collected.',
    },
    {
      key: 'excludePods',
      label: 'Exclude pods (optional)',
      defaultValue: '',
      placeholder: 'e.g. noisy-batch-*, *-cronjob-*',
      helpText: 'Skip logs and metrics from pods whose name matches, in any namespace.',
    },
    {
      key: 'diskQueueGiB',
      label: 'Disk buffer (GiB)',
      defaultValue: String(DEFAULT_DISK_QUEUE_GIB),
      helpText:
        'When Obzly is busy or unreachable, each collector keeps data on its node and sends it ' +
        'later. Size it as the logs one node writes during your longest outage. Logs, traces and ' +
        'metrics can each use this much, on every node at once, so each node needs three times as ' +
        'much free disk, on top of the 15% Kubernetes wants free before it evicts pods.',
      validate: (value) =>
        diskQueueGiB(value) === undefined
          ? `Enter a number from 0.1 to ${MAX_DISK_QUEUE_GIB}.`
          : undefined,
    },
    {
      key: 'taintedNodes',
      label: 'Tainted nodes',
      defaultValue: 'removing',
      options: [
        { value: 'none', label: 'Skip tainted nodes' },
        { value: 'removing', label: 'Only nodes Karpenter is removing' },
        { value: 'all', label: 'Run on every node, whatever its taints' },
      ],
      helpText:
        'With Karpenter, a collector that restarts on a node being removed cannot come back, and ' +
        'the last logs there are lost. The second option prevents that: the collector keeps ' +
        'running until the machine stops. Without Karpenter it changes nothing. The third also covers control plane, GPU ' +
        'and other dedicated nodes, but not Windows, Fargate or virtual nodes.',
    },
    {
      key: 'joinStackTraces',
      label: 'Join stack traces',
      type: 'checkbox',
      defaultValue: 'yes',
      helpText:
        'Stores a stack trace (Java, Python, Node.js, Go, .NET, PHP) as one log instead of one per ' +
        'line, so it counts once and has the right level. A log then arrives a second or two later. ' +
        'Lines of different containers are never joined.',
    },
    {
      key: 'priorityClass',
      label: 'Make room on full nodes',
      type: 'checkbox',
      defaultValue: 'no',
      helpText:
        'Gives the collectors a higher priority (a PriorityClass), so Kubernetes evicts other ' +
        'pods from a full node to start its collector. Those can be your own apps. Without it, a ' +
        'collector waits until there is room, and the node sends nothing.',
    },
    {
      key: 'clusterAgent',
      label: 'Cluster agent',
      type: 'checkbox',
      defaultValue: 'yes',
      helpText:
        'Adds one small Deployment that reads pod phase, restarts, replica counts and node ' +
        'readiness from the Kubernetes API (read-only). Infrastructure uses them for health.',
    },
    {
      key: 'limitUtilization',
      label: 'Limit utilization metrics',
      type: 'checkbox',
      defaultValue: 'no',
      helpText:
        'Adds pod and container CPU/memory as a share of their limits (Infrastructure shows ' +
        'a share of the node otherwise). Needs the nodes/proxy permission, which also reaches ' +
        "the kubelet's exec API on every node, so it is off by default.",
    },
    {
      key: 'hostNetwork',
      label: 'Use host network',
      type: 'checkbox',
      defaultValue: 'no',
      helpText:
        "Runs the collector on each node's network. Needed on EKS Auto Mode (and any node with " +
        'an IMDS hop limit of 1) for cloud/host resource attributes - from pod networking the ' +
        "metadata request is one hop too many. Also makes node network metrics report the node's " +
        'interfaces. Ports 4317, 4318 and 13133 (health check) must be free on every node. OTLP ' +
        'then listens on the node IP (instead of the pod IP), still without authentication.',
    },
  ],
  build: ({ baseUrl, apiKey, fieldValues }) => ({
    filename: 'obzly-otel-collector.yaml',
    language: 'yaml',
    content: buildKubernetesOtelConfig({
      baseUrl,
      apiKey,
      namespace: fieldValues.namespace.trim() || 'obzly-otel',
      clusterName: fieldValues.clusterName?.trim() || undefined,
      includeNamespaces: fieldValues.includeNamespaces,
      excludeNamespaces: fieldValues.excludeNamespaces,
      excludePods: fieldValues.excludePods,
      hostNetwork: fieldValues.hostNetwork === 'yes',
      clusterAgent: fieldValues.clusterAgent !== 'no',
      limitUtilization: fieldValues.limitUtilization === 'yes',
      diskQueueGiB: diskQueueGiB(fieldValues.diskQueueGiB),
      taintedNodes: fieldValues.taintedNodes as TaintedNodes | undefined,
      priorityClass: fieldValues.priorityClass === 'yes',
      joinStackTraces: fieldValues.joinStackTraces !== 'no',
    }),
    instructions:
      `Apply with: kubectl apply -f obzly-otel-collector.yaml. Point in-cluster apps at ` +
      `obzly-otel-collector.${fieldValues.namespace.trim() || 'obzly-otel'}.svc.cluster.local:4317 ` +
      `for OTLP gRPC (or :4318 for HTTP). That in-cluster OTLP endpoint has no authentication: ` +
      `any pod can send to it, so restrict it with a NetworkPolicy if that matters. On a first ` +
      `install, the logs already in each container's log files (usually up to 10 MiB a ` +
      `container) are sent too.`,
  }),
};
