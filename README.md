# grafana-sidecar

A Kubernetes sidecar that provisions Grafana from ConfigMaps and Secrets. One container handles data sources, plugins,
alerting, dashboards, access control and everything Grafana offers through its `/apis` API, such as Git Sync
repositories and folders. It needs no custom resource definitions.

It is meant to replace [k8s-sidecar](https://github.com/kiwigrid/k8s-sidecar) in the
[Grafana Helm chart](https://github.com/grafana-community/helm-charts/tree/main/charts/grafana), where every kind of
provisioning needs its own container.

## How it works

1. The sidecar watches the ConfigMaps and Secrets of all provisioners. A change only marks a provisioner as outdated.
2. When no further change arrives for a second, it writes the complete current state of all outdated provisioners to
   disk. Files are replaced atomically and only if their content differs.
3. Then it asks Grafana to reload, once per provisioner with changed files. A failed reload is repeated until it
   succeeds.

At startup nothing is written before all resources of a provisioner are known, so any number of resources leads to a
single reload.

A small state file next to the provisioned files lets the sidecar clean up after a restart: it removes files whose
resource was deleted in the meantime and repeats a reload that did not happen.

## Configuration

The sidecar reads one YAML file, by default `/etc/grafana-sidecar/config.yaml`. This is enough to replace four
k8s-sidecar containers:

```yaml
provisioners:
  - type: datasources
  - type: alerting
  - type: dashboards
    namespaces: [ALL]
    folderAnnotation: grafana_folder
  - type: repositories
```

All settings with their defaults:

```yaml
grafana:
  url: http://localhost:3000   # May contain a path.
  usernameFile: ""             # See "Credentials".
  passwordFile: ""
  tokenFile: ""
  tokenHeader: Authorization
  caFile: ""
  insecureSkipVerify: false
  timeout: 1m
  namespace: default           # For manifests: "default" is organization 1, "org-2" is organization 2.
kubernetes:
  insecureSkipVerify: false
sync:
  debounce: 1s                 # Sync when no change arrived for this long,
  maxDelay: 10s                # but at the latest after this time.
downloads:                     # See "Downloads".
  enabled: true
  timeout: 10s
  refreshInterval: 5m          # 0s downloads only once.
  usernameFile: ""
  passwordFile: ""
  insecureSkipVerify: false
provisioners: []
```

Settings of every provisioner:

| Setting         | Default                       | Description                                                                     |
|-----------------|-------------------------------|---------------------------------------------------------------------------------|
| `type`          | required                      | See below.                                                                      |
| `name`          | the type                      | Unique name for logs and metrics.                                               |
| `labelSelector` | depends on the type           | Any Kubernetes label selector, such as `grafana_dashboard` or `team in (a, b)`. |
| `resource`      | `both`                        | `configmap`, `secret` or `both`. `secret` for repositories.                     |
| `namespaces`    | the namespace of the pod      | List of namespaces, or `[ALL]`.                                                 |
| `names`         | `[]`                          | Read only these resources, given as `[[namespace/]kind/]name`. Replaces the label selector. |
| `method`        | `watch`                       | `poll` lists the resources periodically instead.                                |
| `pollInterval`  | `1m`                          |                                                                                 |

### Provisioners that write files

| Type             | Default label selector   | Default folder                             |
|------------------|--------------------------|--------------------------------------------|
| `datasources`    | `grafana_datasource`     | `/etc/grafana/provisioning/datasources`    |
| `plugins`        | `grafana_plugin`         | `/etc/grafana/provisioning/plugins`        |
| `access-control` | `grafana_access_control` | `/etc/grafana/provisioning/access-control` |
| `notifiers`      | `grafana_notifier`       | `/etc/grafana/provisioning/notifiers`      |
| `alerting`       | `grafana_alert`          | `/etc/grafana/provisioning/alerting`       |
| `dashboards`     | `grafana_dashboard`      | `/tmp/dashboards`                          |

`access-control` needs Grafana Enterprise, and `notifiers` needs a Grafana version that still has legacy alerting.

| Setting              | Default                        | Description                                                            |
|----------------------|--------------------------------|------------------------------------------------------------------------|
| `folder`             | see above                      | Where files are written.                                               |
| `folderAnnotation`   | `k8s-sidecar-target-directory` | Annotation of a resource with another folder, relative to `folder` or absolute. |
| `additionalFolders`  | `[]`                           | Folders outside of `folder` that the annotation may use.               |
| `folderPerNamespace` | `false`                        | Put files into a subfolder named after the namespace.                  |
| `uniqueFilenames`    | `false`                        | Name files `namespace_<namespace>.<kind>_<name>.<key>`.                |
| `fileMode`           | `"0644"`                       |                                                                        |
| `script`             |                                | Script to run after files changed and before the reload. The image contains `sh`, but no Python. |
| `reload.enabled`     | `true`                         |                                                                        |
| `reload.initial`     | `true`                         | Set to `false` if Grafana starts after the first sync.                 |
| `reload.path`        | depends on the type            | Path of the reload endpoint.                                           |

If several resources provide the same file, the oldest resource wins and a warning is logged.

### Provisioners that apply manifests

These send objects to the `/apis` API of Grafana. ConfigMaps and Secrets contain them as YAML or JSON, with any number
of documents per key:

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: my-repository
  labels:
    grafana_repository: "1"
stringData:
  repository.yaml: |
    apiVersion: provisioning.grafana.app/v0alpha1
    kind: Repository
    metadata:
      name: my-repository
    spec:
      title: My repository
      type: github
      sync: {enabled: true, target: folder, intervalSeconds: 60}
      workflows: []
      github: {url: https://github.com/example/dashboards, branch: main}
    secure:
      token: {create: <token>}
```

To authenticate as a GitHub App, add a `Connection` and reference it in the repository. Both can be in the same Secret.
The private key is the base64-encoded content of the PEM file on a single line:

```yaml
apiVersion: provisioning.grafana.app/v0alpha1
kind: Connection
metadata:
  name: github-app
spec:
  title: GitHub App
  type: github
  url: https://github.com
  github: {appID: "123456", installationID: "7890123"}
  webhook: {disabled: true}
secure:
  privateKey: {create: <base64-encoded PEM>}
---
apiVersion: provisioning.grafana.app/v0alpha1
kind: Repository
metadata:
  name: my-repository
spec:
  title: My repository
  type: github
  connection: {name: github-app}
  github: {url: https://github.com/example/dashboards, branch: main}
  webhook: {disabled: true}
  sync: {enabled: true, target: folder, intervalSeconds: 60}
  workflows: []
```

- Connections are applied before repositories. A repository is skipped while its connection can't be applied.
- A connection without manifest is only deleted when no repository uses it, including repositories created in the UI.
- If no manifest defines or references a connection, the credentials don't need the permission to list them.

`repositories` handles the `Repository` and `Connection` objects of Git Sync. `manifests` handles the kinds you list, and has the default label selector
`grafana_manifest`:

```yaml
provisioners:
  - type: manifests
    resources:                       # Applied in this order.
      - {group: folder.grafana.app, kind: Folder}
      - {group: playlist.grafana.app, kind: Playlist}
```

| Setting          | Default | Description                                                                         |
|------------------|---------|-------------------------------------------------------------------------------------|
| `resources`      |         | Kinds the provisioner may manage. Manifests of other kinds are rejected.            |
| `prune`          | `true`  | Delete objects this provisioner created when their manifest is gone.                |
| `resyncInterval` | `10m`   | How often to look for objects that are missing in Grafana.                          |

- Objects that were not created by the provisioner are never deleted. An object with the name of a manifest is taken over.
- Nothing is deleted while any manifest is invalid or could not be applied.
- Changes made in the Grafana UI are kept until the manifest changes.
- `secure` values are only sent after they changed. A checksum of them is stored in an annotation of the object.

### Credentials

Reloads need a Grafana server admin. The credentials come from the environment variables `GRAFANA_API_USERNAME` and
`GRAFANA_API_PASSWORD`, or `GRAFANA_API_TOKEN`, or from the files in the configuration. Files are read for every
request, so they can be rotated. A token is used instead of a username and password if both are set.

If Grafana rejects the username or password, the sidecar waits five minutes before the next attempt, because Grafana
locks users after repeated failures. A rejected token is tried again after at most one minute. Files are still written
in the meantime.

#### Service account token

The sidecar can log in with the service account of its pod, so that no password has to be stored. Mount a token with its
own audience into the sidecar:

```yaml
volumes:
  - name: grafana-token
    projected:
      sources:
        - serviceAccountToken:
            path: token
            audience: grafana
            expirationSeconds: 3600
```

```yaml
grafana:
  tokenFile: /var/run/secrets/grafana/token   # The mount path of the volume.
  tokenHeader: X-JWT-Assertion
```

Then let Grafana trust the tokens of the cluster. Replace `monitoring:grafana` with the namespace and the name of the
service account:

```ini
[auth.jwt]
enabled = true
header_name = X-JWT-Assertion
username_claim = sub
auto_sign_up = true
jwk_set_url = https://kubernetes.default.svc/openid/v1/jwks
jwk_set_bearer_token_file = /var/run/secrets/kubernetes.io/serviceaccount/token
tls_client_ca = /var/run/secrets/kubernetes.io/serviceaccount/ca.crt
expect_claims = {"aud": ["grafana"]}
role_attribute_path = sub == 'system:serviceaccount:monitoring:grafana' && 'GrafanaAdmin'
role_attribute_strict = true
allow_assign_grafana_admin = true
```

- Keep the comparison with `sub`. Without it, every service account in the cluster can become a Grafana admin.
- Keep the audience. The default token of the pod is meant for the Kubernetes API and must not be sent to Grafana.
- Grafana creates a user named after the `sub` claim at the first login.
- Grafana reads the signing keys with the default token of the pod, so `automountServiceAccountToken` must be on.
- Grafana has only one `[auth.jwt]` section. If users already log in through it, use one of the other credentials.

### Downloads

The content of a key that ends in `.url` is a URL. The sidecar downloads it and drops the suffix from the file name. If
a download fails, the existing file is kept. Basic authentication uses the user info of the URL, or else `URL_USERNAME`
and `URL_PASSWORD` or the configured files. These credentials are sent to every URL found in a resource. The Grafana
credentials are never sent.

## Running

| Flag                   | Default                            | Description                                          |
|------------------------|------------------------------------|------------------------------------------------------|
| `--config.file`        | `/etc/grafana-sidecar/config.yaml` |                                                      |
| `--config.check`       | `false`                            | Validate the configuration and exit.                 |
| `--once`               | `false`                            | Write all files once and exit, for init containers.  |
| `--web.listen-address` | `:8080`                            |                                                      |
| `--log.level`          | `info`                             | `debug`, `info`, `warn` or `error`.                  |
| `--log.format`         | `json`                             | `json` or `logfmt`.                                  |

The recommended setup is a [native sidecar](https://kubernetes.io/docs/concepts/workloads/pods/sidecar-containers/): an
init container with `restartPolicy: Always` and a startup probe on `/readyz`. Grafana then starts with all files in
place, and `reload.initial: false` avoids a needless reload.

- `/readyz` and `/healthz` succeed after the first sync to disk. They don't depend on Grafana.
- `/livez` succeeds while the process runs. Use this one for liveness probes.
- `/metrics` has Prometheus metrics with the prefix `grafana_sidecar_`.

The service account needs `get`, `list` and `watch` for the ConfigMaps and Secrets it reads. With `names`, the
permissions can be limited with `resourceNames`; together with `method: poll`, `get` is enough.

## Coming from k8s-sidecar

| k8s-sidecar                                | grafana-sidecar                                                |
|--------------------------------------------|----------------------------------------------------------------|
| `LABEL`, `LABEL_VALUE`                     | `labelSelector`                                                |
| `FOLDER`, `FOLDER_ANNOTATION`, `FOLDER_PER_NAMESPACE` | `folder`, `folderAnnotation`, `folderPerNamespace`  |
| `NAMESPACE`, `RESOURCE`, `RESOURCE_NAME`   | `namespaces`, `resource`, `names`                              |
| `METHOD=WATCH`, `SLEEP`, `LIST`            | `method: watch`, `method: poll`, `--once`                      |
| `SLEEP_TIME`                               | `pollInterval`                                                 |
| `UNIQUE_FILENAMES`, `DEFAULT_FILE_MODE`    | `uniqueFilenames`, `fileMode`                                  |
| `SCRIPT`, `REQ_SKIP_INIT`                  | `script`, `reload.initial: false`                              |
| `REQ_URL`                                  | `grafana.url` and `reload.path`                                |
| `REQ_USERNAME`, `REQ_PASSWORD`, `REQ_TOKEN_FILE` | see [Credentials](#credentials)                          |
| `SKIP_TLS_VERIFY`, `REQ_SKIP_TLS_VERIFY`   | `insecureSkipVerify` of `kubernetes`, `grafana` and `downloads` |
| `REQ_RETRY_*`, `WATCH_*_TIMEOUT`, `IGNORE_ALREADY_PROCESSED` | not needed                                   |

Different on purpose:

- The folder annotation can't point outside of `folder` and `additionalFolders`.
- `ENABLE_5XX` is gone. Only a successful download replaces a file.
- `REQ_METHOD` and `REQ_PAYLOAD` are gone, because Grafana's reload endpoints don't need them.
- Scripts can't use Python.

Grafana itself keeps a data source or an alerting resource when its file disappears. Use `prune: true` or
`deleteDatasources` in the data source file and the `delete...` lists of alerting files to remove them.

## Development

```sh
make lint test
make e2e   # Needs Docker. Runs the image against a Kubernetes API server and Grafana.
```
