# deployments/ec2/loaddriver

OpenTofu module that provisions a generic load driver instance on EC2 (Graviton4 ARM64,
`c8gd.xlarge` by default) with no benchmark tool installed. Use it for scenarios
whose steps have `type: shell` and that bring their own binary or script. With
`subnet_id`, the module places the instance in the same subnet as the target, so
benchmark traffic stays within the VPC. Without `subnet_id`, it creates its own
dual-stack VPC (IPv4 and IPv6), for a target that is an external service, such
as Supabase projects whose direct database host has an IPv6 address.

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
| `ssh_private_key_path` | Absolute path to the generated SSH private key (written into `./tofu-state/<runID>/loaddriver/`) |

## User data

Installs no benchmark tool. The user data disables the services that cause
benchmark variability (see `deployments/ec2/README.md`) and, when metrics
collection is on, installs the Vector agent. Vector collects the host metrics
without the per-process metrics that the tool-specific modules collect for
their tool, because this module does not know the name of the process.

## Bring your own tool

The EC2 driver provider's bootstrap step (Go-side SCP) uploads the tool, not
this module. It copies every subdirectory next to the scenario YAML into
`~/benchctl/` on the instance. Put the binary or script in such a subdirectory
and call it from a `type: shell` step. Shell steps run in the home directory of
the driver, so the path starts with `~/benchctl/`. A binary must be built for
Linux and for the architecture of the instance (ARM64 by default).

```yaml
suite:
  benchmarks:
    - name: my-benchmark
      steps:
        - name: run
          type: shell
          args:
            command: "~/benchctl/tools/run.sh"
driver:
  provider: ec2
  config:
    module: ./deployments/ec2/loaddriver
    vars:
      region: "{{ inputs.region }}"
```
