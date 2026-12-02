# E2E Tests

To run the MetalLB E2E test suite, you first need to create a development cluster:

```
inv dev-env
```

The above command will create a cluster with backend bgp `frr-k8s`. To deploy development cluster
with other types of bgp backend, you specify that with `--bgp-type` parameter. For example:

```
inv dev-env --bgp-type native
```

Running the E2E tests against the development cluster requires mandatory field `bgp-mode`, which needs
to match the backend bgp the dev-env was created with.

```
inv e2etest --bgp-mode frr-k8s --skip "none|periodic-gratuitous-arp|IPV6|DUALSTACK|FRR-MODE|metrics"
```

Running without `--focus` or `--skip` fails instead of running the whole suite: most tests only
apply to one bgp backend or ip family, so running everything wastes time and reports failures that
are not real. When it fails, it prints the `--skip` value to use for each environment, for example:

```
inv e2etest --bgp-mode frr --skip "none|periodic-gratuitous-arp|IPV6|DUALSTACK|FRRK8S-MODE"
```

The skip values live in `test-skips.yaml` in this directory, which is also what CI uses to build
`--skip` for its e2e matrix job, so the table and that job stay in sync. The e2e-use-operator job
still uses its own hardcoded `--skip` value. With a helm deployment, drop
`periodic-gratuitous-arp` from the value. The `metrics` specs query
Prometheus, which the default development cluster does not deploy, so the
runnable examples above skip them. The `--skip` values in the table do not include
`metrics`, except for `frr-k8s-external`, which already includes it, so on
a cluster without Prometheus add it to the value. To run the metrics
specs, create the cluster with `inv dev-env --with-prometheus` and leave
`metrics` out of the value. For `frr-k8s-external`, keep `metrics` in
the value instead: Prometheus scraping for the external frr-k8s
backend is not set up in either deployment, so the metrics specs
are not supported for that backend.

Run only BGP test suite:

```
inv e2etest --bgp-mode frr-k8s --focus BGP --skip metrics
```

Run only L2 test suite:

```
inv e2etest --bgp-mode frr-k8s --focus L2 --skip metrics
```

Run with additional ginkgo parameters for example:

```
inv e2etest --bgp-mode frr-k8s --skip "none|periodic-gratuitous-arp|IPV6|DUALSTACK|FRR-MODE|metrics" --ginkgo-params="--until-it-fails -v"
```

The test suite will run the appropriate tests against the cluster.
Be sure to cleanup any previously created development clusters using `inv dev-env-cleanup`.


## BGP tests network topology

In order to test the multiple scenarios required for BGP, three different containers are required.
The following diagram describes the network connectivity using the regular kind network, the pods
and the containers involved.

```
  ┌────────────────────────────────────────────┐
  │                exec network                │
  │ ┌─────────┐                                │
  │ │         │                                │
  │ │ Speaker ├────┐      ┌─────────────────┐  │
  │ │         │    │      │                 │  │
  │ └─────────┘    │      │ ibgp-single-hop │  │
  │                │      │                 │  │
  │ ┌─────────┐    │      └─────────────────┘  │
  │ │         │    │                           │
  │ │ Speaker ├────┤   ┌───────────────────────┼──────────────────────────┐
  │ │         │    │   │                       │                          │
  │ └─────────┘    │   │  ┌─────────────────┐  │       ┌────────────────┐ │
  │                │   │  │                 │  │       │                │ │
  │ ┌─────────┐    ├───┼──┤ ebgp-single-hop ├──┼───────┤ ibgp-multi-hop │ │
  │ │         │    │   │  │                 │  │       │                │ │
  │ │ Speaker │    │   │  └─────────────────┘  │       └────────────────┘ │
  │ │         ├────┘   │                       │                          │
  │ └─────────┘        │                       │       ┌────────────────┐ │
  │                    │                       │       │                │ │
  └────────────────────┼───────────────────────┘       │ ebgp-multi-hop │ │
                       │                               │                │ │
                       │       multi-hop-net           └────────────────┘ │
                       │       172.30.0.0/16                              │
                       │  fc00:f853:ccd:e798::/64                         │
                       └──────────────────────────────────────────────────┘
```

The same layout is replicated to validate external routers reachable via a VRF.

So, on top of what's described above, there is another set of 4 containers meant
to be reached using an interface hosted inside a vrf created on the node:

```none
                                                                                           ┌─────────────────────┐
                                                                                           │                     │
                                                                                           │                     │
                                                                                        ┌──┤  ibgp-vrf-multi-hop │
                                           ┌──────────────────────┐                     │  │                     │
                                           │                      │                     │  │                     │
                                           │                      │                     │  └─────────────────────┘
┌───────────────────────┐               ┌──┤  ebgp-vrf-single-hop ├─────────────────────┤
│                       │               │  │                      │                     │  ┌─────────────────────┐
│                       │               │  │                      │   vrf-multihop-net  │  │                     │
│   ┌─────────┐         │               │  └──────────────────────┘                     │  │                     │
│   │         │  ┌──────┤               │                                               └──┤  ebgp-vrf-multi-hop │
│   │ Speaker │  │      │               │                                                  │                     │
│   │         │  │   ───┼───────────────┤                                                  │                     │
│   └─────────┘  │   VRF│  vrf-net      │  ┌──────────────────────┐                        └─────────────────────┘
│                │      │               │  │                      │
│                └──────┤               │  │                      │
│                       │               └──┤  ibgp-vrf-single-hop │
│                  Node │                  │                      │
│                       │                  │                      │
└───────────────────────┘                  └──────────────────────┘

```


The above diagram is implemented in `infra_setup.go`.

## Use Existing Containers

The E2E tests can run while using existing FRR containers that act as the single/multi-hop BGP routers.

To do so, pass the flag `external-containers` with the value of a comma-separated list of containers names.
The valid names are: `ibgp-single-hop` / `ibgp-multi-hop` / `ebgp-single-hop` / `ebgp-multi-hop`.

The test setup will use them instead of creating the external frr containers on its own.

The requirements for this are:
- The external FRR containers must be named as `ibgp-single-hop` / `ibgp-multi-hop` / `ebgp-single-hop` / `ebgp-multi-hop`.
- When running with an multi-hop container, the `ebgp-single-hop` container must be present.
Other than that, the multi-hop containers must be connected to a docker network named
`multi-hop-net`. The test suite will take care of connecting the `ebgp-single-hop` to the multi-hop-net and creating the required static routes between the speakers and the containers, as well as configuring the external FRR containers.
- When using existing container, i.e. `ibgp_single_hop`, you have to mount a directory named `ibgp-single-hop`
that has the initial frr configurations files (vtysh.conf, zebra.conf, daemons, bgpd.conf, bfdd.conf).
See `metallb/e2etest/config/frr` for example.
Note that the test's teardown will delete the directory, so it's recommended to keep a copy of the directory in a different place.
