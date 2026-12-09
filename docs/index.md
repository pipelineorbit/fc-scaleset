---
layout: home

hero:
  name: fc-scaleset
  text: GitHub Actions runners in Firecracker microVMs
  tagline: Every job gets a fresh microVM with its own kernel, on servers you run, thrown away when the job is done.
  image:
    src: /logo.svg
    alt: fc-scaleset
  actions:
    - theme: brand
      text: Quickstart
      link: /guide/quickstart
    - theme: alt
      text: Introduction
      link: /guide/introduction
    - theme: alt
      text: Read the design
      link: /design/
    - theme: alt
      text: GitHub
      link: https://github.com/pipelineorbit/fc-scaleset

features:
  - icon: 🔥
    title: A fresh microVM per job
    details: Each job runs in its own Firecracker microVM under jailer, with a copy of the root file system, its own UID and its own network slot, like GitHub-hosted runners.
  - icon: 🧭
    title: One controller, many servers
    details: "The controller runs every scale set and places runners where there's room. Agents on your servers connect out to it; agent servers need no open ports."
    link: /guide/concepts
    linkText: How it works
  - icon: 🛡️
    title: Isolation first
    details: Guests reach the internet through NAT only. They can't reach the host, each other, the controller or private addresses except explicit operator allowances, or send from another address.
  - icon: 🏢
    title: Any GitHub
    details: github.com, GHE.com or GitHub Enterprise Server, decided by the scale set's URL, with a GitHub App or a personal access token.
  - icon: 📦
    title: Bring your own image
    details: Any OCI artifact that meets the runner contract boots. Start from the stock Ubuntu images or build your own.
  - icon: 📈
    title: See what runs where
    details: "An optional web UI shows servers, scale sets, runners and jobs, with health, history and Prometheus metrics."
    link: /guide/web-ui
    linkText: Configure the dashboard
---
