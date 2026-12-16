---
id: network-usage
name: Network Usage by Application
triggers:
  - network data
  - network usage
  - data usage
  - bandwidth per process
  - network traffic
  - per-process traffic
  - top network
allowed_paths: []
required_bins: []
context_cmd: true
verification_required: false
---
# Network Usage by Application

Report per-application totals only when a read-only accounting source provides them.
Do not infer transferred bytes from listening sockets or interface totals.
