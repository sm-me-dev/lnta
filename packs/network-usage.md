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

Guidance for answering questions about which applications transferred the most network data.

## Evidence requirements
- Report per-application totals only when a read-only accounting source provides them, and state its time range and units.
- Distinguish current live traffic from historical totals. Do not infer bytes transferred from listening sockets, process names, `/proc/net/dev`, or interface totals.
- Do not install packages, start capture tools, enable accounting, read process arguments or environments, or invoke commands that require elevation.
- Check only for existing accounting tools or logs relevant to the request. Batch independent checks into one bounded `inspect_system.commands` call.
- If no per-application accounting source is already available, say so plainly and offer supported alternatives, such as interface totals or a future opt-in monitoring setup.

## Safety
All inspection is read-only and uses the existing sandbox. This pack has no writable paths.
