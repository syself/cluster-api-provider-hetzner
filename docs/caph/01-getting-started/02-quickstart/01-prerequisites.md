---
title: Prerequisites
description: Automate provisioning, upgrading, and operating Kubernetes clusters on Hetzner infrastructure with Cluster API for a production-ready setup.
metatitle: Tools Needed to Work With Cluster API Provider Hetzner
ogTitle: Tools for Cluster API Provider Hetzner.
ogDescription: Automate Kubernetes on Hetzner with Cluster API production setup.
---

This guide goes through all the necessary steps to create a cluster on Hetzner infrastructure (on HCloud).

> [!NOTE]
> The cluster templates in this repository and guide are for development only, not production. CAPH itself is used in production by teams that build and maintain their own Cluster API setup. If you want production Kubernetes in your own Hetzner account without operating CAPH or cluster lifecycle maintenance yourself, [Syself Autopilot](https://syself.com/hetzner) is a separate managed Kubernetes platform rather than an add-on to these templates. Compare both options in [Syself Autopilot vs CAPH](https://syself.com/compare/syself-vs-caph), or [book a call](https://syself.com/demo) with our engineers.

There are certain prerequisites that you need to comply with before getting started with this guide.

<Steps>

<Step>Install Helm</Step>

Helm is a package manager that facilitates the installation and management of applications in a Kubernetes cluster. Refer to the [official docs](https://helm.sh/docs/intro/install/) for installation.

<Step>Understand Cluster API and clusterctl</Step>

Cluster API Provider Hetzner uses Cluster API to create a cluster in provider Hetzner. So, it is essential to understand Cluster API before getting started with the cluster creation on Hetzner infrastructure. It is a subproject of Kubernetes focused on providing declarative APIs and tooling to simplify provisioning, upgrading, and operating multiple Kubernetes clusters. Know more about Cluster API from its [official documentation](https://cluster-api.sigs.k8s.io/introduction).

`clusterctl` is the command-line tool used for managing the lifecycle of a Cluster API management cluster. Learn more about `clusterctl` and its commands from the official documentation of Cluster API [here](https://cluster-api.sigs.k8s.io/reference/clusterctl/overview).

</Steps>
