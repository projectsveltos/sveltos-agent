#!/usr/bin/env bash
set -euo pipefail

NAMESPACE="${1:-projectsveltos}"
COUNT=5000

echo "Creating ${COUNT} fake-cluster objects in namespace ${NAMESPACE}..."

# --- ConfigMaps ---
# 30 eventsource keys + 30 healthcheck keys + 30 reloader keys per ConfigMap
# ≈ 90 entries × ~60 bytes each → ~5 KB per object before transform.
python3 -c "
import sys
ns = sys.argv[1]
n  = int(sys.argv[2])
objs = []
for i in range(1, n + 1):
    lines = []
    for k in range(30):
        lines.append('  eventsource-trigger-{k:02d}-source-{k:02d}: eventsource-resource-name-{k:02d}'.format(k=k))
    for k in range(30):
        lines.append('  healthcheck-chc-{k:02d}-hc-{k:02d}: healthcheck-resource-name-{k:02d}'.format(k=k))
    for k in range(30):
        lines.append('  reloader-reloader-resource-name-{k:02d}: reloader-resource-name-{k:02d}'.format(k=k))
    objs.append('---\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: fake-cluster-{num:04d}-sveltoscluster\n  namespace: {ns}\ndata:\n{data}\n'.format(
        num=i, ns=ns, data='\n'.join(lines)))
print(''.join(objs))
" "$NAMESPACE" "$COUNT" | kubectl apply -f -

# --- HealthCheckReports ---
# One report per cluster; resources list carries 20 entries to bulk up the object.
python3 -c "
import sys
ns = sys.argv[1]
n  = int(sys.argv[2])
objs = []
for i in range(1, n + 1):
    name = 'fake-cluster-{:04d}'.format(i)
    resources = '\n'.join(
        '  - group: apps\n    version: v1\n    kind: Deployment\n    namespace: {ns}\n    name: deploy-{k:02d}\n    healthStatus: Healthy\n    message: all replicas up'.format(ns=ns, k=k)
        for k in range(20)
    )
    objs.append('''---
apiVersion: lib.projectsveltos.io/v1beta1
kind: HealthCheckReport
metadata:
  name: fake-hcr-{num:04d}
  namespace: {ns}
  labels:
    healthcheckreport.projectsveltos.io/cluster-name: \"{name}\"
    healthcheckreport.projectsveltos.io/cluster-type: sveltoscluster
spec:
  clusterNamespace: {ns}
  clusterName: \"{name}\"
  clusterType: SveltosCluster
  healthCheckName: fake-healthcheck
  resourceStatuses:
{resources}
'''.format(num=i, ns=ns, name=name, resources=resources))
print(''.join(objs))
" "$NAMESPACE" "$COUNT" | kubectl apply -f -

# --- EventReports ---
# One report per cluster; resources list carries 20 entries.
python3 -c "
import sys
ns = sys.argv[1]
n  = int(sys.argv[2])
objs = []
for i in range(1, n + 1):
    name = 'fake-cluster-{:04d}'.format(i)
    resources = '\n'.join(
        '  - group: \"\"\n    version: v1\n    kind: ConfigMap\n    namespace: {ns}\n    name: cm-{k:02d}'.format(ns=ns, k=k)
        for k in range(20)
    )
    objs.append('''---
apiVersion: lib.projectsveltos.io/v1beta1
kind: EventReport
metadata:
  name: fake-er-{num:04d}
  namespace: {ns}
  labels:
    eventreport.projectsveltos.io/cluster-name: \"{name}\"
    eventreport.projectsveltos.io/cluster-type: sveltoscluster
spec:
  clusterNamespace: {ns}
  clusterName: \"{name}\"
  clusterType: SveltosCluster
  eventSourceName: fake-eventsource
  resources:
{resources}
'''.format(num=i, ns=ns, name=name, resources=resources))
print(''.join(objs))
" "$NAMESPACE" "$COUNT" | kubectl apply -f -

echo "Done. Created ${COUNT} x (ConfigMap + HealthCheckReport + EventReport)."
