---
title: Hetzner bare metal
description: Explanation of the Hetzner offerings, and the available cluster flavors with bare metal servers.
metatitle: Introduction to Using Hetzner Bare Metal Servers as Nodes with CAPH
---

Hetzner have two offerings primarily:

1. `Hetzner Cloud`/`Hcloud` for virtualized servers
2. `Hetzner Dedicated`/`Robot` for bare metal servers

In this guide, we will focus on creating a cluster from baremetal servers.

## Flavors of Hetzner Bare Metal

Now, there are different ways you can use baremetal servers, you can use them as controlplanes or as worker nodes or both. Based on that we have created some templates and those templates are released as flavors in GitHub releases.

These flavors can be consumed using [clusterctl](https://main.cluster-api.sigs.k8s.io/user/quick-start.html#install-clusterctl) tool:

To use bare metal servers for your deployment, you can choose one of the following flavors:

| Flavor                                         | What it does                                                                                                                          |
| ---------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------- |
| `hetzner-baremetal-control-planes-remediation` | Uses bare metal servers for control plane nodes and worker nodes, with custom remediation (try to reboot failed machines first).      |
| `hetzner-baremetal-control-planes`             | Uses bare metal servers for control plane nodes and worker nodes, with normal remediation (unprovision and recreate failed machines). |
| `hetzner-hcloud-control-planes`                | Uses hcloud servers for control plane nodes and bare metal servers for worker nodes.                                                  |

In Cluster API terms, remediation is the automatic recovery behavior for failed or unhealthy
machines. For bare metal control planes, `custom remediation` tries a reboot first and only falls
back to replacement if needed (unless the Node is already gone, in which case it replaces the
machine right away). `Normal remediation` directly replaces the failed machine by unprovisioning
and recreating it.

> [!NOTE]
> These flavors are only for demonstration purposes and should not be used in production.

## Purchasing Bare Metal Servers

If you want to create a cluster with bare metal servers, you will also need to set up the robot credentials. For setting robot credentials, as described in the [reference](/docs/caph/03-reference/06-hetzner-bare-metal-machine-template.md), you need to purchase bare metal servers beforehand manually.

## Running bare metal in production without maintaining the stack yourself

CAPH handles Hetzner server and load-balancer reconciliation as an open-source building block. If you want production bare-metal Kubernetes on Hetzner with automated OS lifecycle, tested releases, daily security triage, and direct engineer support maintained for you, see [Syself Autopilot on Hetzner](https://syself.com/hetzner) and [Bare-Metal Kubernetes](https://syself.com/features/bare-metal-kubernetes).
