# CRDs of CloudNativePG

`postgresql.cnpg.io_clusters.yaml` and `postgresql.cnpg.io_databases.yaml` are the
CRDs of CloudNativePG 1.31.0 as the project publishes them
(`config/crd/bases` of github.com/cloudnative-pg/cloudnative-pg, tag v1.31.0),
unchanged. The envtest suite loads them, so that the API server checks the
Cluster and the Databases of the operator against the real schema. Replace them
when the installer moves to another release of CloudNativePG.
