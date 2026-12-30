# grafana-sidecar

A Kubernetes sidecar that provisions Grafana from ConfigMaps and Secrets. One container handles data sources, plugins,
alerting, dashboards and access control. It needs no custom resource definitions.

It is meant to replace [k8s-sidecar](https://github.com/kiwigrid/k8s-sidecar) in the
[Grafana Helm chart](https://github.com/grafana-community/helm-charts/tree/main/charts/grafana), where every kind of
provisioning needs its own container.

## Development

```sh
make lint test
make image # Needs GoReleaser and Docker.
```

## License

[MIT](LICENSE)
