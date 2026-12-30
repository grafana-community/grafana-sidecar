# grafana-sidecar

A Kubernetes sidecar that provisions Grafana from ConfigMaps and Secrets. One container handles data sources, plugins,
alerting, dashboards, access control, the admin password and everything Grafana offers through its `/apis` API, such as
Git Sync repositories and folders. It needs no custom resource definitions.

It is meant to replace [k8s-sidecar](https://github.com/kiwigrid/k8s-sidecar) in the
[Grafana Helm chart](https://github.com/grafana-community/helm-charts/tree/main/charts/grafana), where every kind of
provisioning needs its own container, and the init container that downloads dashboards.

It needs Grafana 13.4 or later.

## How it works

1. The sidecar watches the ConfigMaps and Secrets of all provisioners. A change only marks a provisioner as outdated.
2. When no further change arrives for a second, it writes the complete current state of all outdated provisioners to
   disk. Files are replaced atomically and only if their content differs.
3. Then it asks Grafana to reload, once per provisioner with changed files. A failed reload is repeated until it
   succeeds.

Dashboards, Git Sync repositories and other API objects are not written to disk. The sidecar sends those that changed to
the API of Grafana instead of a reload.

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
kubernetes:
  insecureSkipVerify: false
  events: false                # See "Events".
sync:
  debounce: 1s                 # Sync when no resource changed for this long,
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
| `resource`      | `both`                        | `configmap`, `secret` or `both`. `secret` for repositories. Dashboards also allow `none`. |
| `namespaces`    | the namespace of the pod      | List of namespaces, or `[ALL]`.                                                 |
| `names`         | `[]`                          | Read only these resources, given as `[[namespace/]kind/]name`. Replaces the label selector. They have to fit to `namespaces` and `resource`. |
| `method`        | `watch`                       | `poll` lists the resources periodically instead.                                |
| `pollInterval`  | `1m`                          |                                                                                 |

### Changing the configuration

The sidecar looks for changes of the configuration file every ten seconds and uses the new one without a restart, so
Grafana doesn't restart either. Kubernetes needs up to about a minute to update a mounted ConfigMap.

- If the new configuration can't be used, an error is logged and the last one stays in use. The metric
  `grafana_sidecar_config_last_reload_successful` is 0 then.
- The sidecar reads all resources again and compares them with Grafana, as after a restart. `/readyz` keeps succeeding
  in the meantime. Counters in `/metrics` start again at zero.
- If a provisioner that writes files is removed or gets another `folder`, its old files are deleted. Objects that a
  provisioner has created through the API stay in Grafana.
- Flags, environment variables and volumes only change with a restart of the pod. This also applies to a folder that
  needs a new volume, and to permissions that the service account doesn't have yet.
- Don't mount the file with `subPath`, because Kubernetes doesn't update such files.
- An annotation with a checksum of the configuration, as is common in Helm charts, still restarts the whole pod. Remove
  it to benefit from this.

### Provisioners that write files

| Type             | Default label selector   | Default folder                             |
|------------------|--------------------------|--------------------------------------------|
| `datasources`    | `grafana_datasource`     | `/etc/grafana/provisioning/datasources`    |
| `plugins`        | `grafana_plugin`         | `/etc/grafana/provisioning/plugins`        |
| `access-control` | `grafana_access_control` | `/etc/grafana/provisioning/access-control` |
| `alerting`       | `grafana_alert`          | `/etc/grafana/provisioning/alerting`       |
| `dashboards` with `target: files` | `grafana_dashboard` | `/tmp/dashboards`              |

`access-control` needs Grafana Enterprise.

| Setting              | Default                        | Description                                                            |
|----------------------|--------------------------------|------------------------------------------------------------------------|
| `folder`             | see above                      | Where files are written.                                               |
| `folderAnnotation`   | `k8s-sidecar-target-directory` | Annotation of a resource with another folder, relative to `folder` or absolute. |
| `additionalFolders`  | `[]`                           | Folders outside of `folder` that the annotation may use. Created if they are missing. |
| `folderPerNamespace` | `false`                        | Put files into a subfolder named after the namespace.                  |
| `uniqueFilenames`    | `false`                        | Name files `namespace_<namespace>.<kind>_<name>.<key>`.                |
| `fileMode`           | `"0644"`                       |                                                                        |
| `reload.enabled`     | `true`                         |                                                                        |
| `reload.initial`     | `true`                         | Set to `false` if Grafana starts after the first sync.                 |
| `reload.path`        | depends on the type            | Path of the reload endpoint.                                           |

`alerting` can also use the API instead of files, see [Alerting through the API](#alerting-through-the-api).

Keys that end in `.json.gz` are decompressed and lose the `.gz`.

If several resources provide the same file, the oldest resource wins and a warning is logged.

### Dashboards

The `dashboards` provisioner sends dashboards to the API of Grafana. This needs no shared volume, no dashboard provider
and no reload. Keys of ConfigMaps and Secrets that end in `.json` contain either the classic JSON of a dashboard, or an
object of the API `dashboard.grafana.app`, which is what Grafana exports for dashboards with the V2 schema.

Dashboards that are too large for a ConfigMap can be compressed with gzip. The key has to end in `.json.gz`. Kubernetes
stores it in `binaryData`, for example with `kubectl create configmap my-dashboard --from-file=dashboard.json.gz`.
Downloads can be compressed as well. The limit is 16 MiB after decompression.

```yaml
provisioners:
  - type: dashboards
    folder: Kubernetes
    folderAnnotation: grafana_folder
```

| Setting              | Default                        | Description                                                            |
|----------------------|--------------------------------|------------------------------------------------------------------------|
| `target`             | `api`                          | `files` writes files instead, see below.                               |
| `folder`             |                                | Folder in Grafana, such as `Team/Service`. The default is the top level. |
| `folderAnnotation`   | `k8s-sidecar-target-directory` | Annotation of a resource with another folder, relative to `folder`, or from the top level if it starts with `/`. |
| `folderBase`         | `/tmp/dashboards`              | Removed from absolute paths, so that annotations for k8s-sidecar work: `/tmp/dashboards/Team` is the same as `Team`. As in k8s-sidecar, absolute paths ignore `folderPerNamespace`. |
| `folderPerNamespace` | `false`                        | Put dashboards into a subfolder named after the namespace.             |
| `prune`              | `true`                         | Delete dashboards whose source was removed.                            |
| `resyncInterval`     | `10m`                          | How often to look for dashboards that somebody else changed or deleted. |

- Folders are found by their titles and created if they are missing. They are never deleted. If several folders have the
  same title, the oldest one is used.
- The folder `General` is the top level, as in Grafana.
- A dashboard with the `uid` of an existing one replaces it, and is deleted together with its source.
- A dashboard without a `uid` gets one that depends on where it comes from.
- Grafana shows the dashboards as provisioned and rejects changes in the UI.
- If a dashboard becomes invalid, can't be downloaded or is rejected by Grafana, the last version stays in Grafana. This
  also holds if its `uid` changes.
- A change that somebody makes through the API is reverted by the next resync, unless it was made while the sidecar was not
  running.
- Dashboards appear shortly after Grafana has started, because the API has to be up.
- When Grafana comes back after an outage, all dashboards are checked again, in case it lost its database.
- A refresh interval below `min_refresh_interval` of Grafana is raised to it.
- Dashboards with an old `schemaVersion` work. Grafana migrates them, so it doesn't validate them against its schema.

With `target: files`, the dashboards are [written to files](#provisioners-that-write-files) as with k8s-sidecar. Grafana
then needs a dashboard provider for the folder. Use this for the settings of a provider, such as `allowUiUpdates`.

#### Dashboards from grafana.com and other URLs

The provisioner can also download dashboards that are listed in the configuration:

```yaml
provisioners:
  - type: dashboards
    dashboards:
      - path: Kubernetes/node-exporter.json   # Goes to the folder "Kubernetes".
        grafanaCom: {id: 1860, revision: 37}
        inputs: {DS_PROMETHEUS: prometheus}
      - path: private.json
        url: https://gitlab.example.com/api/v4/projects/1/repository/files/dashboard.json/raw
        headers:
          - name: PRIVATE-TOKEN
            value: $__file{/etc/secrets/gitlab-token}
```

| Setting      | Description                                                                                            |
|--------------|--------------------------------------------------------------------------------------------------------|
| `path`       | Folder and a unique name, relative to `folder` or absolute. With `target: files`, this is the file.   |
| `grafanaCom` | `id` and `revision` of a dashboard on grafana.com. It is downloaded once per start of the sidecar.     |
| `url`        | Any other URL. It is downloaded again after `downloads.refreshInterval`.                               |
| `headers`    | Request headers. After a redirect to another host, only `Accept` is sent.                              |
| `base64`     | `true` if the response is encoded with base64.                                                         |
| `title`      | New title of the dashboard.                                                                            |
| `datasource` | Replaces every data source that is given by name, but not those given by type and UID. Only for classic dashboards, use `inputs` with the V2 schema. |
| `inputs`     | Values for placeholders such as `${DS_PROMETHEUS}` or `$DS_PROMETHEUS`.                                |

`url` and `headers` can contain `$__file{<path>}`, `$__env{<name>}` and `${<name>}`, as in the configuration of Grafana.
It is an error if the variable is not set. If a download
fails or doesn't return a dashboard, the last version is kept and the download is repeated.

With `resource: none`, the provisioner doesn't read ConfigMaps and Secrets and needs no access to the Kubernetes API.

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
- Grafana refuses to delete a connection that a repository still uses, for example one created in the UI. The connection
  stays then, and the next sync tries again.
- If no manifest defines or references a connection, the credentials don't need the permission to list them.

`repositories` handles the `Repository` and `Connection` objects of Git Sync. `manifests` handles the kinds you list, and
has the default label selector `grafana_manifest`:

```yaml
provisioners:
  - type: manifests
    resources:                       # Applied in this order, so list what others need first.
      - {group: folder.grafana.app, kind: Folder}
      - {group: playlist.grafana.app, kind: Playlist}
```

| Setting          | Default | Description                                                                         |
|------------------|---------|-------------------------------------------------------------------------------------|
| `resources`      |         | Kinds the provisioner may manage. Manifests of other kinds are rejected.            |
| `prune`          | `true`  | Delete objects this provisioner created when their manifest is gone.                |
| `resyncInterval` | `10m`   | How often to look for objects that are missing in Grafana.                          |

- Objects that were not created by the provisioner are never deleted. An object with the name of a manifest is taken over, and is then deleted together with it.
- Nothing is deleted while any manifest is invalid or could not be applied.
- Changes made in the Grafana UI are kept until the manifest changes.
- `secure` values are only sent after the ConfigMap or Secret that contains them has changed. An annotation of the object
  has the UID and the version of that resource, but nothing that depends on the values. Values that are removed from the
  manifest are also removed in Grafana.
- An object without the annotation `grafana.app/folder` is at the top level.
- Objects exported from Grafana can be used as manifests. Fields, labels and annotations that only
  Grafana sets, such as `uid` or `grafana.app/createdBy`, are ignored.
- Manifests are applied before alerting and dashboards, which can use their folders. While the manifest of a folder can't
  be applied, its dashboards wait for it.
- If several provisioners of an organization provide the same object, a warning is logged and one of them always wins. This
  also applies to dashboards with the same `uid`.

#### Alerting through the API

By default, `alerting` writes the provisioning files that Grafana has always supported. With `target: api`, it applies
manifests of the [alert rule](https://grafana.com/docs/grafana/latest/developer-resources/api-reference/http-api/alert-rules/)
and [notification](https://grafana.com/docs/grafana/latest/developer-resources/api-reference/http-api/alert-notifications/)
APIs instead. Unlike with files, objects are deleted when their manifest is gone.

```yaml
provisioners:
  - type: alerting
    target: api
```

```yaml
apiVersion: notifications.alerting.grafana.app/v1beta1
kind: TimeInterval
metadata:
  name: alerting-weekends   # Starts with the name of the provisioner.
spec:
  name: weekends
  time_intervals:
    - weekdays: [saturday, sunday]
```

It handles `Folder`, `TemplateGroup`, `TimeInterval`, `Receiver`, `InhibitionRule`, `RoutingTree`, `RecordingRule`,
`AlertRule` and `RuleSequence`, and applies them in this order, so that rules find their folder and receiver.

- **Names:** Grafana doesn't store who created notification objects. The sidecar therefore only deletes those with a name
  that starts with the name of the provisioner and a dash, such as `alerting-weekends`. Others are applied, but never
  deleted. Don't use this prefix for objects of your own. If several provisioners handle notification objects of an
  organization, no name may start with the name of another one and a dash. Rules, rule sequences and folders can have
  any name.
- Grafana shows the objects as provisioned and rejects changes in the UI.
- The default notification policy is the `RoutingTree` with the name `user-defined`. It keeps its last state when the
  manifest is gone.
- After a restart, the sidecar updates every rule and notification object once, because Grafana doesn't store the
  checksums. This adds a version to the history of the rules, but doesn't reset the state of alerts.
- The settings of a `Receiver` contain its passwords, so put it into a Secret.
- Before you switch from files, let Grafana delete the old objects with the `delete...` lists of the files. An object
  with the same title would otherwise be rejected.

### Admin password

Grafana only uses `admin_password` when it creates its database, so a later change has no effect. The provisioner
`admin-password` makes up for that. It has no settings of its own, but reads the same environment variables as Grafana:

```yaml
provisioners:
  - type: admin-password
```

| Variable                           | Description                                                                    |
|------------------------------------|--------------------------------------------------------------------------------|
| `GF_SECURITY_ADMIN_USER`           | Login name, by default `admin`. The user has to exist and is not renamed.      |
| `GF_SECURITY_ADMIN_PASSWORD`       | Password. There is no default.                                                 |

Give the sidecar the same variables as Grafana. There are three ways to set them, and the sidecar supports all of them:

| Value                                                     | A new password is set                       |
|-----------------------------------------------------------|---------------------------------------------|
| `secretKeyRef` to a Secret                                | after a restart of the pod, because Kubernetes doesn't change the environment of a running container |
| `GF_SECURITY_ADMIN_PASSWORD=$__file{/etc/secrets/password}` | without a restart, when the mounted Secret changes |
| `GF_SECURITY_ADMIN_PASSWORD__FILE=/etc/secrets/password`  | without a restart, but see below            |

- The distroless images of Grafana ignore variables that end in `__FILE`, and start with the password `admin`. Use
  `$__file{<path>}` there. It works with all images.
- Mount the Secret into both containers, but not with `subPath`, because Kubernetes doesn't update such files.
- The password can contain `${<name>}` and `$__env{<name>}`, which Grafana replaces with an environment variable. The
  sidecar needs this variable, too. If it is missing, the password is not changed.
- The sidecar first tries to log in with the password, and changes it only if that fails. Changing it logs the user out
  everywhere.
- It does so when it starts, when a file changes and when Grafana is back after an outage. A password that was changed in
  the UI stays until then.
- The [credentials](#credentials) of the sidecar must not depend on this password, because the old one stops working. Use
  the [service account token](#service-account-token). A service account token of Grafana itself is not enough, because
  this needs a server admin.
- Grafana refuses the change if the login form is disabled, or if the user comes from an external login such as LDAP.
- Grafana answers with "Failed to update user password" if the password is shorter than four characters or doesn't match
  its password policy. The same happens if the password is right, but Grafana blocks the user for some minutes after
  failed logins. The sidecar then tries to log in again after six minutes.

### Organizations

Provisioners that use the API can work on another organization of Grafana than the first one:

```yaml
provisioners:
  - type: dashboards
  - type: dashboards
    name: dashboards-team
    labelSelector: grafana_dashboard_team
    organization: {id: 2}
```

The organization has to exist, the sidecar doesn't create it. Until then, Grafana rejects the objects and the sidecar
tries again, but Grafana itself starts. Provisioners that write files don't have this setting. Set `orgId` in the files
instead, and note that Grafana doesn't start if such an organization is missing.

The user of the sidecar needs access to the organization. For the
[service account token](#service-account-token), this gives it the admin role in all organizations:

```ini
[auth.jwt]
org_attribute_path = aud
org_mapping = grafana:*:Admin
```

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

This is about ConfigMaps and Secrets. For dashboards in the configuration, see
[above](#dashboards-from-grafanacom-and-other-urls).

The content of a key that ends in `.url` is a URL. The sidecar downloads it and drops the suffix from the filename. If
a download fails, the existing file or dashboard is kept. Basic authentication uses the user info of the URL, or else `URL_USERNAME`
and `URL_PASSWORD` or the configured files. These credentials are sent to every URL found in a resource. The Grafana
credentials are never sent.

If a server redirects a download to another host, or from HTTPS to HTTP, the credentials, the configured headers and the
original URL are not sent there. This also applies to dashboards in the configuration.

### Events

ConfigMaps and Secrets have no status. With `kubernetes.events: true`, the sidecar creates a Kubernetes Event of the type
`Warning` for a resource if something in it can't be used. There are no Events for successes.

```console
$ kubectl events --for configmap/my-dashboard
LAST SEEN   TYPE      REASON    OBJECT                   MESSAGE
5s          Warning   Invalid   ConfigMap/my-dashboard   Key dashboard.json: the title is missing
```

| Reason           | Meaning                                                                          |
|------------------|----------------------------------------------------------------------------------|
| `Invalid`        | The content can't be read, or its name, kind or folder is not allowed.           |
| `Duplicate`      | It is ignored, because another resource provides the same file or object.        |
| `DownloadFailed` | The URL in a `.url` key can't be downloaded.                                     |
| `WriteFailed`    | The file can't be written.                                                       |
| `ApplyFailed`    | Grafana rejected the dashboard or object.                                        |

- The service account additionally needs `create` and `patch` for `events` in the namespaces of the resources. A
  repeated failure only updates the count of the Event. Without the permission, only an error is logged.
- `kubectl describe` shows the Events of ConfigMaps, but not those of Secrets. Use `kubectl events` for them.
- More people can usually read Events than Secrets. Events of Secrets therefore only have the key and the kind of the
  failure. The details are in the log.
- If a reload fails, there is no Event, because Grafana doesn't tell which file is the reason.
- Kubernetes deletes Events, after an hour by default. An Event also stays that long if the failure is fixed.
- With `--once`, no Events are created.

## Running

| Flag                   | Default                            | Description                                          |
|------------------------|------------------------------------|------------------------------------------------------|
| `--config.file`        | `/etc/grafana-sidecar/config.yaml` |                                                      |
| `--config.check`       | `false`                            | Validate the configuration and exit.                 |
| `--config.reload-interval` | `10s`                          | How often to look for changes of the configuration file. `0` disables it. |
| `--once`               | `false`                            | Write all files once and exit, for init containers.  |
| `--web.listen-address` | `:8080`                            |                                                      |
| `--log.level`          | `info`                             | `debug`, `info`, `warn` or `error`.                  |
| `--log.format`         | `json`                             | `json` or `logfmt`.                                  |

The recommended setup is a [native sidecar](https://kubernetes.io/docs/concepts/workloads/pods/sidecar-containers/): an
init container with `restartPolicy: Always` and a startup probe on `/readyz`. Grafana then starts with all files in
place, and `reload.initial: false` avoids a needless reload.

- The image is based on distroless and runs as user 65532. If other containers share its volumes, set `fsGroup` or run it
  with the user of Grafana, `runAsUser: 472`.
- `GOMEMLIMIT` is set to 90 % of the memory limit of the container, unless the variable is set. The sidecar
  only watches the metadata of ConfigMaps and Secrets, and reads their content one by one when they change. With 500
  dashboards of 40 KB each, it needs less than 50 MB. Downloaded dashboards and manifests are kept in memory.
- `/readyz` and `/healthz` succeed after the first sync to disk. They don't depend on Grafana.
  If a native sidecar restarts while it can't read from Kubernetes, `/readyz` keeps failing. Its startup probe makes the
  whole pod not ready then, so Grafana gets no traffic from its Service although it still runs.
- `/livez` succeeds while the process runs. Use this one for liveness probes.
- `/metrics` has Prometheus metrics with the prefix `grafana_sidecar_`.

The service account needs `get`, `list` and `watch` for the ConfigMaps and Secrets it reads. With `names`, the
permissions can be limited with `resourceNames`; together with `method: poll`, `get` is enough.

### Clusters without native sidecars

Kubernetes before 1.29 doesn't support native sidecars by default. Run the sidecar twice there, with the same image,
configuration and volumes:

```yaml
initContainers:
  - name: grafana-sidecar-init
    image: ghcr.io/grafana-community/grafana-sidecar
    args: [--once]
    volumeMounts: &sidecarMounts
      - {name: sidecar-config, mountPath: /etc/grafana-sidecar}
      - {name: provisioning, mountPath: /etc/grafana/provisioning}
containers:
  - name: grafana-sidecar
    image: ghcr.io/grafana-community/grafana-sidecar
    volumeMounts: *sidecarMounts
  - name: grafana
    # ...
```

- The init container writes all files and exits, so Grafana starts with them. It skips everything that goes to the API of
  Grafana, and never contacts Grafana. If something can't be read within a minute or can't be written, it fails, and
  Kubernetes starts it again. A failed download is only logged.
- The normal container continues with the state in the volumes. It only reloads Grafana for files that have changed since
  the init container ran, and it applies what goes to the API as soon as Grafana is up.

## Coming from k8s-sidecar

Dashboards go to the API by default, so the shared volume and the dashboard provider for them can be removed. Grafana
deletes the dashboards of a removed provider when it starts, and the sidecar then creates them again with the same UID.

| k8s-sidecar                                | grafana-sidecar                                                |
|--------------------------------------------|----------------------------------------------------------------|
| `LABEL`, `LABEL_VALUE`                     | `labelSelector`                                                |
| `FOLDER`, `FOLDER_ANNOTATION`, `FOLDER_PER_NAMESPACE` | `folder`, `folderAnnotation`, `folderPerNamespace`  |
| `NAMESPACE`, `RESOURCE`, `RESOURCE_NAME`   | `namespaces`, `resource`, `names`                              |
| `METHOD=WATCH`, `SLEEP`, `LIST`            | `method: watch`, `method: poll`, `--once`                      |
| `SLEEP_TIME`                               | `pollInterval`                                                 |
| `UNIQUE_FILENAMES`, `DEFAULT_FILE_MODE`    | `uniqueFilenames`, `fileMode`                                  |
| `REQ_SKIP_INIT`                            | `reload.initial: false`                                        |
| `REQ_URL`                                  | `grafana.url` and `reload.path`                                |
| `REQ_USERNAME`, `REQ_PASSWORD`, `REQ_TOKEN_FILE` | see [Credentials](#credentials)                          |
| `SKIP_TLS_VERIFY`, `REQ_SKIP_TLS_VERIFY`   | `insecureSkipVerify` of `kubernetes`, `grafana` and `downloads` |
| `REQ_RETRY_*`, `WATCH_*_TIMEOUT`, `IGNORE_ALREADY_PROCESSED` | not needed                                   |

Different on purpose:

- The folder annotation can't point outside of `folder` and `additionalFolders`.
- There are no notifiers, because Grafana has removed legacy alerting.
- `ENABLE_5XX` is gone. Only a successful download replaces a file.
- `REQ_METHOD` and `REQ_PAYLOAD` are gone, because Grafana's reload endpoints don't need them.
- `SCRIPT` is gone. The image has no shell or other tools that a script could use.
- `.json.gz` files are decompressed.

Grafana itself keeps a data source or an alerting resource when its file disappears. Use `prune: true` or
`deleteDatasources` in the data source file and the `delete...` lists of alerting files to remove them.

### The dashboard download script of the Helm chart

The list `dashboards` of the provisioner replaces the init container `download-dashboards`:

| Helm chart                                     | grafana-sidecar                                                             |
|------------------------------------------------|-----------------------------------------------------------------------------|
| Dashboard provider                             | `path` or `folder`. No provider is needed.                                  |
| `gnetId`, `revision`                           | `grafanaCom`. The revision is required, the chart uses 1 by default.        |
| `url`, `title`, `b64content`                   | `url`, `title`, `base64`                                                    |
| `datasource` with a string, or with a list     | `datasource`, or `inputs`                                                   |
| `token`, `bearerToken`, `basic`, `gitlabToken`, `acceptHeader` | `headers`                                                   |
| `curlOptions`                                  | `headers` and `downloads.timeout`                                           |

- The chart calls `curl` with `-k` by default. The sidecar verifies certificates unless `downloads.insecureSkipVerify` is
  set.
- A failed download doesn't keep Grafana from starting.
- `title` changes only the title of the dashboard, not of panels that happen to have the same indentation.

## Development

```sh
make lint test
make image # Needs GoReleaser and Docker.
make e2e   # Needs Docker. Uses Testcontainers to run the image with a Kubernetes API server and Grafana.
```

### Releases

Every merge into `main` that changes the sidecar creates a release. The title of the pull request decides the version:

| Title                                | Next version after 0.1.0 |
| ------------------------------------ | ------------------------ |
| `feat: …`, `feat!: …` or `fix!: …`   | 0.2.0                    |
| `fix: …`                             | 0.1.1                    |
| `docs: …` or `chore: …`              | No release               |

Breaking changes don't lead to 1.0.0 as long as `version_ceiling` is set in [.semrel.yaml](.semrel.yaml).

## License

[MIT](LICENSE)
