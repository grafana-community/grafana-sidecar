# Security Policy

This repository contains the community-maintained grafana-sidecar, which provisions Grafana from ConfigMaps and Secrets.
It is not the source code of Grafana itself.
Please check the [scope](#scope) below before you send a report, so it reaches the right people.

## Scope

### In scope: the sidecar

Report a vulnerability here if it is caused by the code, the container image or the documentation in this repository, for example:

* Credentials or the content of Secrets leaked through logs, Kubernetes Events, metrics, files or requests to other hosts
* Files written outside the configured folders
* ConfigMaps or Secrets that are used although the configuration excludes them
* Changes in Grafana that the configuration doesn't allow, for example in another organization
* Overly broad RBAC rules or insecure settings in the documented examples
* Issues in the CI workflows and the release process of this repository

### Out of scope: Grafana Labs products

Vulnerabilities in Grafana and other products of Grafana Labs are **not** handled here.

Report those to Grafana Labs as described in their [security policy](https://github.com/grafana/.github/blob/main/SECURITY.md).

Vulnerabilities in the Grafana Helm chart belong to the [Helm charts repository](https://github.com/grafana-community/helm-charts/blob/main/SECURITY.md), and those in third-party dependencies to their upstream projects.

If the sidecar uses a dependency or base image with a known vulnerability that is already fixed in a newer release, you don't need a private report.
Open a regular issue or pull request to update the version instead.

If you are not sure whether an issue is caused by the sidecar or by Grafana, report it here.
The maintainers will help you route it.

## How To Report a Vulnerability

If you think you have found a vulnerability in this repository, please report it to us through coordinated disclosure.

**Please do not report security vulnerabilities through public issues, discussions, or pull requests.**

Instead, report it [privately on GitHub](https://github.com/grafana-community/grafana-sidecar/security/advisories/new) (**Security** tab → **Report a vulnerability**).

Please include as much of the information listed below as you can to help us better understand and resolve the issue:

* The affected version(s)
* The type of issue (for example path traversal, privilege escalation or leaked secret)
* Impact of the issue, including how an attacker might exploit the issue
* Step-by-step instructions to reproduce the issue
* The configuration, ConfigMaps and Secrets required to reproduce the issue
* The affected source file(s)
* Proof-of-concept or exploit code (if possible)

This information will help us triage your report more quickly.

The sidecar is maintained by volunteers from the community.
We will do our best to respond in a timely manner, but we cannot guarantee response or fix times.

## Supported Versions

Only the latest release is supported.
A fix will only be provided in a new release.
If you are using an older version, please upgrade to the latest release.
