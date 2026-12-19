[![CI](https://github.com/projectsveltos/sveltos-agent/actions/workflows/main.yaml/badge.svg)](https://github.com/projectsveltos/sveltos-agent/actions)
[![OpenSSF Scorecard](https://api.securityscorecards.dev/projects/github.com/projectsveltos/sveltos-agent/badge)](https://scorecard.dev/viewer/?uri=github.com/projectsveltos/sveltos-agent)
[![CodeQL](https://github.com/projectsveltos/sveltos-agent/actions/workflows/codeql.yaml/badge.svg)](https://github.com/projectsveltos/sveltos-agent/actions/workflows/codeql.yaml)
[![Release](https://img.shields.io/github/v/release/projectsveltos/sveltos-agent)](https://github.com/projectsveltos/sveltos-agent/releases)
[![License](https://img.shields.io/badge/license-Apache-blue.svg)](LICENSE)
[![Slack](https://img.shields.io/badge/join%20slack-%23projectsveltos-brighteen)](https://join.slack.com/t/projectsveltos/shared_invite/zt-1hraownbr-W8NTs6LTimxLPB8Erj8Q6Q)
[![LinkedIn](https://custom-icon-badges.demolab.com/badge/LinkedIn-0A66C2?logo=linkedin-white&logoColor=fff)](https://www.linkedin.com/company/projectsveltos/)
[![X URL](https://img.shields.io/twitter/url/https/twitter.com/projectsveltos.svg?style=social&label=Follow%20%40projectsveltos)](https://x.com/projectsveltos)

👋 Welcome to **Projectsveltos**!

<div align="center">

| 🌐 Website | 📚 Documentation | 📅 Book a Demo | 💼 Enterprise Support | 🏢 Adopters |
|:---:|:---:|:---:|:---:|:---:|
| [Visit](https://website.projectsveltos.io) | [Get Started](https://projectsveltos.github.io/sveltos/) | [Schedule 30 min](https://cal.com/gianluca-mardente-nuclsu/30min) | [Contact Us](mailto:gianluca@projectsveltos.io) | [View List](https://github.com/projectsveltos/adopters/blob/main/ADOPTERS.md) |

</div>

# Sveltos

<p align="center">
  <img src="https://raw.githubusercontent.com/projectsveltos/sveltos/main/docs/assets/logo.png" width="200">
  <img src="https://raw.githubusercontent.com/projectsveltos/sveltos/main/docs/assets/mascott/admiral-sveltopus-fleet-whitebg.png" width="220" alt="Admiral Sveltopus, the Sveltos mascot">
</p>

Please refer to sveltos [documentation](https://projectsveltos.github.io/sveltos/).

## What sveltos-agent does

Sveltos agent is a Sveltos micro service in charge of evaluating, in managed clusters, the policies the management cluster asks for. It watches the Kubernetes resources those policies refer to and reports the result back to the management cluster:

1. it classifies the cluster, processing [Classifier](https://github.com/projectsveltos/libsveltos/blob/main/api/v1beta1/classifier_types.go) instances;
2. it evaluates the health of Kubernetes resources, processing [HealthCheck](https://github.com/projectsveltos/libsveltos/blob/main/api/v1beta1/healthcheck_type.go) instances;
3. it evaluates events for Kubernetes resources, processing [EventSource](https://github.com/projectsveltos/libsveltos/blob/main/api/v1beta1/eventsource_type.go) instances;
4. it detects changes to the ConfigMaps and Secrets mounted by workloads, processing [Reloader](https://github.com/projectsveltos/libsveltos/blob/main/api/v1beta1/reloader_type.go) instances.

It gets automatically deployed in each managed cluster, or in the management cluster when Sveltos runs in agentless mode.

Please refer to the sveltos [documentation](https://projectsveltos.github.io/sveltos/) for more information.

## Sveltos Enterprise features

This repository contains the open source sveltos-agent. Two features are available only in the Sveltos Enterprise build of sveltos-agent, and require a valid Sveltos Enterprise license:

1. serving several clusters from one sveltos-agent (`--group-config-map`);
2. restricting the namespaces watched, so a narrow RBAC is enough (`--watch-namespaces`).

With this open source build, `--watch-namespaces` is ignored (all namespaces are watched) and `--group-config-map` makes sveltos-agent exit with an error saying a premium feature is required.

## Extending sveltos-agent

`pkg/app` is the entry point (`app.Run()`). A different build can provide the premium features, before calling `app.Run()`, with `app.SetGroupRunner` and `app.SetWatchScopeFactory`.

## Contributing

❤️ Your contributions are always welcome! If you want to contribute, have questions, noticed any bug or want to get the latest project news, you can connect with us in the following ways:

1. Open a bug/feature enhancement on github [![contributions welcome](https://img.shields.io/badge/contributions-welcome-brightgreen.svg?style=flat)](https://github.com/projectsveltos/sveltos-agent/issues)
2. Chat with us on the Slack in the #projectsveltos channel [![Slack](https://img.shields.io/badge/join%20slack-%23projectsveltos-brighteen)](https://join.slack.com/t/projectsveltos/shared_invite/zt-1hraownbr-W8NTs6LTimxLPB8Erj8Q6Q)
3. [Contact Us](mailto:support@projectsveltos.io)

## License

Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
