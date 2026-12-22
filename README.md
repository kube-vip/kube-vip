# kube-vip

High Availability and Load-Balancing

![](https://github.com/kube-vip/kube-vip/raw/main/kube-vip.png)

[![Build and publish main image regularly](https://github.com/kube-vip/kube-vip/actions/workflows/main.yaml/badge.svg)](https://github.com/kube-vip/kube-vip/actions/workflows/main.yaml) [![LFX Health Score](https://img.shields.io/static/v1?label=Health%20Score&message=Healthy&color=A7F3D0&logo=linuxfoundation&logoColor=white&style=flat)](https://insights.linuxfoundation.org/project/kube-vip) [![LFX Active Contributors](https://img.shields.io/static/v1?label=Active%20contributors%20(1Y)&message=212&color=0094FF&logo=linuxfoundation&logoColor=white&style=flat)](https://insights.linuxfoundation.org/project/kube-vip)

## Overview
Kubernetes Virtual IP and Load-Balancer for both control plane and Kubernetes services

The idea behind `kube-vip` is a small self-contained Highly-Available option for all environments, especially:

- Bare-Metal
- Edge (arm / Raspberry PI)
- Virtualisation
- Pretty much anywhere else :)

**NOTE:** All documentation of both usage and architecture are now available at [https://kube-vip.io](https://kube-vip.io).

For upgrading an existing install in place (static Pod or DaemonSet), see the [upgrade guide](https://kube-vip.io/docs/upgrade/).

### Upgrading deployments that share Service VIPs

Starting in v1.3.0, kube-vip accepts a shared VIP only when all Services using
it have `externalTrafficPolicy: Cluster`. With per-Service leader election
(`svc_election=true`), those Services must also use the same lease.

Check every shared VIP before upgrading from v1.2.x to v1.3.1 or later.

1. List your LoadBalancer Services with `kubectl get services --all-namespaces`.
   Look for a VIP used by more than one Service. Check the
   `kube-vip.io/loadbalancerIPs` annotation, the legacy `spec.loadBalancerIP`
   field, and the assigned external IPs.
2. If a Service needs `externalTrafficPolicy: Local` to preserve the client
   source IP, give it its own VIP. Set `kube-vip.io/loadbalancerIPs` to an
   available address reserved for that Service. Remove its previous
   `kube-vip.io/leaseName` annotation if present, since only `Cluster` Services
   can use that annotation. Update any clients and DNS records that use the
   old address.
3. To keep a shared VIP, set `externalTrafficPolicy: Cluster` on each Service
   using it. This can change the client IP seen by the backend. With
   per-Service election enabled, set `kube-vip.io/leaseName` to the same lease
   on each Service. A bare lease name resolves in the Service's namespace.
   If the Services span namespaces, use the same `namespace/name` value and
   ensure kube-vip can manage the lease in that namespace. Verify that each
   Service answers on its own port before upgrading.

These two Services use the same VIP and lease in one namespace. Replace the
example address, selector, and ports with values from your deployment.

```yaml
apiVersion: v1
kind: Service
metadata:
  name: web
  annotations:
    kube-vip.io/loadbalancerIPs: "192.0.2.40"
    kube-vip.io/leaseName: shared-web
spec:
  type: LoadBalancer
  externalTrafficPolicy: Cluster
  selector:
    app: web
  ports:
    - port: 80
      targetPort: 80
---
apiVersion: v1
kind: Service
metadata:
  name: web-alt
  annotations:
    kube-vip.io/loadbalancerIPs: "192.0.2.40"
    kube-vip.io/leaseName: shared-web
spec:
  type: LoadBalancer
  externalTrafficPolicy: Cluster
  selector:
    app: web
  ports:
    - port: 8080
      targetPort: 80
```

### BGP forwarding-node advertisements

Set the Service annotation `kube-vip.io/bgp-forwarding-node: "true"` to have
every kube-vip BGP speaker advertise the Service VIP with a ready endpoint's
**node InternalIP** as its next hop, rather than the advertising speaker itself.
This works with both `externalTrafficPolicy: Local` and `Cluster`; use `Local`
to keep traffic on the selected endpoint node and preserve client source IPs.
The destination node still needs kube-proxy or an equivalent Service datapath
to deliver VIP traffic to the endpoint.

Speakers choose the first eligible node in sorted node-name order, independently
for each VIP address family. EndpointSlice and legacy Endpoints watches both
support this mode. Endpoints without a node name are excluded. When endpoints
change, kube-vip replaces the next hop; when none remain, it withdraws the route.
The endpointless-Service opt-in does not override this withdrawal behavior.

This mode requires BGP with Service and global leader election disabled, and
cannot be combined with MP-BGP next-hop rewriting. The Kubernetes credentials
must permit `get` on Nodes. Each selected node must expose an InternalIP in the
VIP's address family, and that IP must be reachable from the upstream router.
Configure the router to accept third-party next hops without rewriting them.
Services sharing a VIP must agree on its next hop; conflicting next hops are
rejected rather than silently replacing another Service's route.

### Running kube-vip as a binary

[GitHub releases](https://github.com/kube-vip/kube-vip/releases) have
statically linked Linux binaries attached for `amd64`, `arm64`, `arm` (ARMv7),
`ppc64le` and `s390x`, named `kube-vip-linux-<arch>`, along with a
`kube-vip-checksums.txt` file holding their SHA-256 checksums. They let
kube-vip run directly on a host, for example as a systemd service next to
control plane components that are themselves deployed as binaries.

```shell
VERSION=vX.Y.Z # the release to install
ARCH=amd64
curl -fsSLO "https://github.com/kube-vip/kube-vip/releases/download/${VERSION}/kube-vip-linux-${ARCH}"
curl -fsSLO "https://github.com/kube-vip/kube-vip/releases/download/${VERSION}/kube-vip-checksums.txt"
sha256sum --check --ignore-missing kube-vip-checksums.txt
sudo install -m 0755 "kube-vip-linux-${ARCH}" /usr/local/bin/kube-vip
```

The binary accepts the same flags and environment variables as the container
image. Run it as root (or with `CAP_NET_ADMIN` and `CAP_NET_RAW`) so it can
manage addresses and send ARP. It reads `/etc/kubernetes/admin.conf` by
default, and `--autodetectcp` makes it reach the API server running on the same
host instead of the VIP it is about to bring up. To use a different kubeconfig,
set `--k8sConfigPath` and put the local API server address in the
`kubernetes_addr` environment variable. A minimal control plane VIP in ARP mode
as a systemd unit:

```ini
[Unit]
Description=kube-vip
Wants=network-online.target
After=network-online.target

[Service]
ExecStart=/usr/local/bin/kube-vip manager --interface eth0 --address 192.168.0.40 \
    --controlplane --arp --leaderElection --autodetectcp
Restart=always
RestartSec=5

[Install]
WantedBy=multi-user.target
```

`make release-binaries` builds the same set of binaries locally into `dist/`.

### Verifying release artifacts

Container images and release binaries are signed keylessly with
[cosign](https://docs.sigstore.dev/cosign/signing/overview/) using the GitHub Actions
OIDC identity. Release images and binaries also have a signed SLSA build
provenance attestation available through the GitHub attestation API, and each
image has a signed CycloneDX SBOM attestation in the registry.

Signatures and SBOM attestations are attached in both the current Sigstore
bundle format and the legacy cosign format, so cosign v3 (recommended) and
cosign v2 can verify the same artifacts.

For images published by a release (`ghcr.io/kube-vip/kube-vip:<version>`,
`plndr/kube-vip:<version>`, and the corresponding `kube-vip-iptables` images):

```shell
VERSION=vX.Y.Z # the release to verify

cosign verify "ghcr.io/kube-vip/kube-vip:${VERSION}" \
  --certificate-identity-regexp '^https://github\.com/kube-vip/kube-vip/\.github/workflows/release\.yaml@refs/tags/v' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com

cosign verify-attestation --type cyclonedx "ghcr.io/kube-vip/kube-vip:${VERSION}" \
  --certificate-identity-regexp '^https://github\.com/kube-vip/kube-vip/\.github/workflows/release\.yaml@refs/tags/v' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com

gh attestation verify "oci://ghcr.io/kube-vip/kube-vip:${VERSION}" --repo kube-vip/kube-vip
```

The same cosign commands work with the Docker Hub names (`plndr/kube-vip`,
`plndr/kube-vip-iptables`).

Nightly images built from `main` are signed by `.github/workflows/main.yaml`;
use the same commands with the `main` tag and this identity:

```shell
cosign verify ghcr.io/kube-vip/kube-vip:main \
  --certificate-identity https://github.com/kube-vip/kube-vip/.github/workflows/main.yaml@refs/heads/main \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
```

Release binaries are covered by `kube-vip-checksums.txt`. Verify the checksums
signature before trusting the hashes, then check the provenance of an
individual binary:

```shell
cosign verify-blob kube-vip-checksums.txt \
  --bundle kube-vip-checksums.txt.sigstore.json \
  --certificate-identity-regexp '^https://github\.com/kube-vip/kube-vip/\.github/workflows/release-binaries\.yaml@' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
sha256sum --check --ignore-missing kube-vip-checksums.txt

gh attestation verify kube-vip-linux-amd64 --repo kube-vip/kube-vip
```

### Runtime configuration files

The `manager` and `service` commands accept strict YAML or JSON configuration
with `--config-file PATH` or the `config_file` environment variable. Values are
resolved in this order: explicitly supplied CLI flags, environment variables,
configuration file, then command defaults. An explicitly supplied `false`, `0`,
or empty string overrides lower-priority sources; an omitted value does not.
`--config-file` takes precedence over `config_file` when both are set.

Configuration keys use the documented external names (for example `enableARP`,
`dnsDualStackMode`, and `bgpConfig.routerID`). Unknown keys are rejected. Runtime-
derived `isDualStack` and `requireDualStack`, the bootstrap `configFile` key, and
generator-only `loadBalancers`, `bgpPeers`, `singleNode`, `startAsLeader`, and
`addPeersAsBackends` keys are intentionally not accepted in runtime files.
Use `bgpConfig.peers` for BGP peers; the legacy single `bgpPeerConfig` form is
also accepted and normalized into the runtime peer list.

## Features

Kube-Vip was originally created to provide a HA solution for the Kubernetes control plane, over time it has evolved to incorporate that same functionality into Kubernetes service type [load-balancers](https://kubernetes.io/docs/concepts/services-networking/service/#loadbalancer).

- VIP addresses can be both IPv4 or IPv6
- Control Plane with ARP (Layer 2) or BGP (Layer 3)
- Control Plane using either [leader election](https://godoc.org/k8s.io/client-go/tools/leaderelection) or [raft](https://en.wikipedia.org/wiki/Raft_(computer_science))
- Control Plane HA with kubeadm (static Pods)
- Control Plane HA with K3s/and others (daemonsets)
- Service LoadBalancer using [leader election](https://godoc.org/k8s.io/client-go/tools/leaderelection) for ARP (Layer 2)
- Service LoadBalancer using multiple nodes with BGP
- Service LoadBalancer address pools per namespace or global
- Service LoadBalancer address via (existing network DHCP)
- Service LoadBalancer address exposure to gateway via UPNP
- Egress! Kube-vip will utilise a service loadbalancer as both the ingress and **egress** for a pod. 
- ... manifest generation, vendor API integrations and many more...

For Services using native nftables egress and per-Service leader election, kube-vip
retries transient SNAT failures while the VIP stays advertised. With
`externalTrafficPolicy: Local`, the leader can use the ready endpoint seen by its
watcher while publishing the active endpoint annotation is failing. The leader also
checks the programmed SNAT rules about once a minute by default and repairs missing
rules. To change the interval, set `--egressVerificationInterval=30`, the
`egress_verification_interval` environment variable, or `egressVerificationInterval`
in the config file. The interval is in seconds. A value of `0` uses the default
of 60 seconds.

## Prometheus metrics

kube-vip exposes a Prometheus endpoint at `/metrics` by default. See the
[metrics reference](docs/metrics.md) for the complete metric catalog,
configuration, labels, and example queries.

## Why?

The purpose of `kube-vip` is to simplify the building of HA Kubernetes clusters, which at this time can involve a few components and configurations that all need to be managed. This was blogged about in detail by [thebsdbox](https://twitter.com/thebsdbox/) here -> [https://thebsdbox.co.uk/2020/01/02/Designing-Building-HA-bare-metal-Kubernetes-cluster/#Networking-load-balancing](https://thebsdbox.co.uk/2020/01/02/Designing-Building-HA-bare-metal-Kubernetes-cluster/#Networking-load-balancing).

### Alternative HA Options

`kube-vip` provides both a floating or virtual IP address for your kubernetes cluster as well as load-balancing the incoming traffic to various control-plane replicas. At the current time to replicate this functionality a minimum of two pieces of tooling would be required:

**VIP**:
- [Keepalived](https://www.keepalived.org/)
- [UCARP](https://ucarp.wordpress.com/)
- Hardware Load-balancer (functionality differs per vendor)


**LoadBalancing**:
- [HAProxy](http://www.haproxy.org/)
- [Nginx](http://nginx.com)
- Hardware Load-balancer (functionality differs per vendor)

All of these would require a separate level of configuration and in some infrastructures multiple teams in order to implement. Also when considering the software components, they may require packaging into containers or if they’re pre-packaged then security and transparency may be an issue. Finally, in edge environments we may have limited room for hardware (no HW load-balancer) or packages solutions in the correct architectures might not exist (e.g. ARM). Luckily with `kube-vip` being written in GO, it’s small(ish) and easy to build for multiple architectures, with the added security benefit of being the only thing needed in the container.

## Troubleshooting and Feedback

### Log format

kube-vip writes text logs by default. To use JSON with `manager` or `service`,
set `vip_logformat` in the container's environment:

```yaml
env:
  - name: vip_logformat
    value: "json"
```

You can also pass `--logFormat=json` or set `logFormat: json` in a runtime
configuration file. The usual configuration precedence applies: explicit flags
override environment variables, which override the file. Use `text` or an empty
value to select text output; other format names are rejected.

Each JSON log entry is written to stderr on a single line, with `time`, `level`
and `msg` followed by any attributes supplied by the logging call. For example:

```json
{"time":"2026-10-30T12:00:00Z","level":"INFO","msg":"kube-vip.io","version":"...","build":"..."}
```

Timestamps use RFC3339 strings, including fractional seconds when present. If
you need milliseconds since the Unix epoch instead, add this to the same `env`
section:

```yaml
  - name: vip_logtimestampformat
    value: "unix-ms"
```

The equivalent flag is `--logTimestampFormat=unix-ms`, or you can set
`logTimestampFormat: unix-ms` in the configuration file. This writes `time` as
an integer JSON number. Set the option to `rfc3339`, or leave it empty, to use
the default format. Other timestamp formats are rejected. This option only
affects top-level time-valued `time` fields in JSON logs; time attributes with
other names or inside groups keep their original representation.

Log verbosity is still controlled by `--log` or `vip_loglevel`: `-4` for debug,
`0` for info, `4` for warnings and `8` for errors. In JSON mode, Go's standard
`log` calls are assigned INFO because they carry no severity information.
Kubernetes library logs from `klog`, including `client-go`, use the same JSON
handler. The klog adapter also maps legacy `klog.Warning*` calls to INFO, so
both kinds of messages are filtered out at WARN or ERROR thresholds. Existing
klog verbosity settings and text-mode logging are unchanged.

When generating a Pod or DaemonSet manifest, the JSON and Unix-millisecond
options are carried into the container's environment. Default manifests stay
the same.

Logging is configured after the runtime configuration has been loaded, so
errors reading that configuration can still appear as text. Manifest YAML,
`version` output and the SIGUSR1 diagnostic dump keep their existing formats.
Panic/fatal stack traces and independent library loggers other than klog also
keep their existing output.

### SELinux and IPVS kernel modules

When using IPVS load balancing on nodes with SELinux enforcing, kube-vip may be
blocked from requesting kernel modules from inside the container. Symptoms can
include the kube-vip pod entering `Error` or `CrashLoopBackOff`, logs that show
`ensure IPVS kernel modules are loaded`, or audit denials for `module_request`
from `container_t`.

Load the required IPVS modules on every node that can run kube-vip before
deploying it:

```shell
sudo modprobe ip_vs
sudo modprobe ip_vs_rr
```

To persist this across reboots, add the modules to a file such as
`/etc/modules-load.d/kube-vip-ipvs.conf`:

```text
ip_vs
ip_vs_rr
```

Preloading only the required modules is preferred to enabling the SELinux
`domain_kernel_load_modules` boolean for containers.

### Metrics and profiling

kube-vip runs two independent observability HTTP servers. Metrics are on by
default and profiling is off.

#### Metrics endpoint

Metrics are exposed on `:2112` by default, configurable with
`--prometheusHTTPServer` or `prometheus_server`. An empty value disables the
server.

Exposed metrics cover service reconciliation events and errors, leader election
transitions, BGP session state and build info (version, build, node).

#### BGP Monitoring Protocol (BMP)

In BGP mode kube-vip can report its BGP sessions and routes to one or more
[BMP (RFC 7854)](https://www.rfc-editor.org/rfc/rfc7854) stations, such as
[pmacct](https://www.pmacct.net/) or [OpenBMP](https://www.openbmp.org/). kube-vip
connects to each station, retries with a backoff while it is unreachable, and
sends Peer Up and Peer Down notifications for every BGP session.

- `bgp_bmp_servers` / `--bgpBmpServers` / `bgpConfig.bmp.servers`: comma-separated
  stations, each written as `<IPv4 address>[:<port>]` or `[<IPv6 address>][:<port>]`.
  The port defaults to `11019`.
- `bgp_bmp_policy` / `--bgpBmpPolicy` / `bgpConfig.bmp.policy`: the routes sent in
  Route Monitoring messages (default `local-rib`)
  - `local-rib`: the best routes in kube-vip's RIB ([RFC 9069](https://www.rfc-editor.org/rfc/rfc9069)),
    including the control plane and Service VIP routes kube-vip advertises
  - `pre-policy` / `post-policy`: the routes received from each peer, before or
    after import policy
  - `all`: all of the above
- `bgp_bmp_statistics_timeout` / `--bgpBmpStatisticsTimeout` / `bgpConfig.bmp.statisticsTimeout`:
  the interval in seconds between Statistics Reports for each established session,
  between `15` and `65535`. The default `0` sends none.

```yaml
# Kubernetes manifest
containers:
  - name: kube-vip
    env:
      - name: bgp_enable
        value: "true"
      - name: bgp_bmp_servers
        value: "192.168.0.10,[fd00::10]:5000"
      - name: bgp_bmp_statistics_timeout
        value: "60"
```

kube-vip refuses to start when a station is not an IP address, is listed twice,
or when the policy or statistics interval is invalid.

#### pprof endpoints (debug only)

Profiling can be enabled with `--enablePprof` CLI flag or `enable_pprof` env variable, and listens on
`127.0.0.1:6060` by default. The address can be configured with `--pprofHTTPServer` or
`pprof_server`.

```yaml
# Kubernetes manifest
containers:
  - name: kube-vip
    env:
      - name: enable_pprof
        value: "true"
      - name: pprof_server
        value: "127.0.0.1:1234"
```

Profiles available under `/debug/pprof/`: `profile` (CPU), `heap`, `allocs`,
`goroutine`, `threadcreate`, `trace`, `cmdline` and `symbol`. 

### BGP communities

In BGP mode kube-vip can attach BGP communities to every route it advertises,
covering both the control plane VIP and Service VIPs. Upstream routers can then
match on them to apply routing policy, for example to set local preference or to
keep VIP routes from being exported further.

- `bgp_communities` / `--bgpCommunities`: comma-separated [RFC 1997](https://www.rfc-editor.org/rfc/rfc1997)
  communities, each written as `<0-65535>:<0-65535>` or as a well-known community
  name such as `no-export`, `no-advertise`, `no-export-subconfed`, `no-peer` or `blackhole`
- `bgp_large_communities` / `--bgpLargeCommunities`: comma-separated [RFC 8092](https://www.rfc-editor.org/rfc/rfc8092)
  large communities, each written as `<0-4294967295>:<0-4294967295>:<0-4294967295>`

```yaml
# Kubernetes manifest
containers:
  - name: kube-vip
    env:
      - name: bgp_enable
        value: "true"
      - name: bgp_communities
        value: "65000:100,no-export"
      - name: bgp_large_communities
        value: "4200000000:1:2"
```

In a runtime configuration file, use the `bgpConfig.communities` and
`bgpConfig.largeCommunities` lists. kube-vip refuses to start when a community
cannot be parsed.

### Gateway API `LoadBalancer` services with no endpoints

Some Gateway API controllers create `LoadBalancer` services that intentionally have no Endpoints/EndpointSlices backends.

If you want kube-vip to reconcile such a service, opt in with:

```yaml
metadata:
  annotations:
    kube-vip.io/allow-reconcile-without-endpoints: "true"
spec:
  type: LoadBalancer
  externalTrafficPolicy: Cluster
```

Scope:
- Works only with `externalTrafficPolicy: Cluster`
- No effect for `Local`
- Default endpoint-gated behavior remains unchanged for services without this annotation

Please raise issues on the GitHub repository and as mentioned check the documentation at [https://kube-vip.io](https://kube-vip.io/).

## Community Tools

- **[KubeStellar Console — Guided kube-vip Install](https://console.kubestellar.io/missions/install-kube-vip)** — A step-by-step guided installation experience for kube-vip with pre-flight checks, validation, troubleshooting, and rollback support.

## Contributing

Thanks for taking the time to join our community and start contributing! We welcome pull requests. Feel free to dig through the [issues](https://github.com/kube-vip/kube-vip/issues) and jump in.

:warning: This project has issue compiling on MacOS, please compile it on linux distribution

Additionally it is now relatively easy and quick to develop with [skaffold](https://skaffold.dev/), and the `skaffold.yaml` exists within the root folder of the git repository.

### Set up a kind development environment

1. `kind create cluster --config ./testing/kind.yaml`
2. `kubectl apply -f https://kube-vip.io/manifests/rbac.yaml`
3. Create a load balancer range `configMap` from the kind cluster
4. Apply the CCM manifest
5. Start skaffold with `skaffold dev`
6. Start developing and see changes applied in real-time.

## Star History

[![Star History Chart](https://star-history.dera.page/svg?repos=kube-vip/kube-vip&type=Date)](https://star-history.dera.page/#kube-vip/kube-vip&type=date)
[![FOSSA Status](https://app.fossa.com/api/projects/git%2Bgithub.com%2Fkube-vip%2Fkube-vip.svg?type=shield)](https://app.fossa.com/projects/git%2Bgithub.com%2Fkube-vip%2Fkube-vip?ref=badge_shield)


## License
[![FOSSA Status](https://app.fossa.com/api/projects/git%2Bgithub.com%2Fkube-vip%2Fkube-vip.svg?type=large)](https://app.fossa.com/projects/git%2Bgithub.com%2Fkube-vip%2Fkube-vip?ref=badge_large)
