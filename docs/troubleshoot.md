# Troubleshooting


## Control Plane Migration

Older versions of the ACL (<= v1.21.0) extensions do not create the necessary `OwnerReference`s for the cleanup of EnvoyFilters after CPM. You should reconcile your shoot cluster once **BEFORE** doing the CPM. Manual cleanup of orphaned EnvoyFilter objects in the seed cluster can be done with:
```sh
# Assuming the istio ingress namespace is `istio-ingress` and your shoot cluster is in project `my-project` and has the name `my-shoot`, you can run:

for f in $(kubectl get envoyfilters.networking.istio.io -n istio-ingress | grep -E 'acl-.*-shoot--my-project--my-shoot' | awk '{print $1}'); do
kubectl delete envoyfilters.networking.istio.io -n istio-ingress $f
done
```
