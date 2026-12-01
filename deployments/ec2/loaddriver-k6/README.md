# deployments/ec2/loaddriver-k6

OpenTofu module that provisions a k6 load driver instance on EC2 (Graviton4 ARM64,
`c8gd.xlarge` by default). With `subnet_id`, the module places the instance in
the same subnet as the target, so benchmark traffic stays within the VPC.
Without `subnet_id`, it creates its own dual-stack VPC (IPv4 and IPv6), for a
target that is an external service, such as Supabase projects whose direct
database host has an IPv6 address.

## Inputs

| Variable | Description |
|----------|-------------|
| `instance_type` | EC2 instance type (e.g. `c8gd.xlarge`) |
| `subnet_id` | Subnet of the target (`target.outputs.subnet_id`). When not set, the module creates its own VPC. |
| `placement_group_name` | Placement group of the target (`target.outputs.placement_group_name`). When not set, the driver is in no placement group. |

## Outputs

| Output | Description |
|--------|-------------|
| `public_ip` | Public IP of the driver instance (used by benchctl for SSH/SCP bootstrap) |
| `ssh_private_key_path` | Absolute path to the generated SSH private key (written into `./tofu-state/<runID>/loaddriver-k6/`) |

## User data

Installs the k6 release that the k6 adapter pins (pre-built binary from GitHub releases) at `/usr/local/bin/k6`. For each k6 step whose script imports an extension, k6 gets a binary with the pinned extensions from Grafana's build service, so the instance needs access to the internet.

## Script upload

The EC2 driver provider's bootstrap step (Go-side SCP) uploads the script
directories, not this module. It copies every subdirectory next to the
scenario YAML into `~/benchctl/` on the instance, where `benchctl resume`
resolves step commands relative to the scenario file path.

## benchctl binary delivery

The bootstrap (`benchctl run --async`) copies the scenario YAML over and SSHes
in to start `benchctl resume`, but it delivers no benchctl binary. Put the
binary at `~/benchctl/benchctl` on the instance before provisioning completes.

Options (pick one):

1. **Cross-compile locally** and point the scenario at it:
   ```bash
   GOOS=linux GOARCH=arm64 go build -o ./bin/benchctl-linux-arm64 ./cmd/benchctl
   ```
   Then uncomment `benchctl_binary` in `scenarios/k6-edge-ec2.yaml`.

2. **Build on the instance**: SSH in with the generated key and either clone
   the repo (if you have SSH-agent forwarding or a deploy key wired up) or
   copy the source, then `go build ./cmd/benchctl`.

3. **Manual SCP** of a pre-built arm64 binary from wherever CI produces it.
