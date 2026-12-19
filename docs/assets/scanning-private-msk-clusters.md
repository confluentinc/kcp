# Scan Private MSK Clusters Through a Lambda

`kcp scan clusters --via-lambda` scans an MSK cluster from inside its VPC. kcp creates a temporary AWS Lambda function in the cluster's subnets, runs the scan there, and deletes the function. You do not need a bastion host or any other network path from your machine to the brokers.

## When to use it

Use `--via-lambda` when the MSK brokers are private and your machine cannot reach them. If your machine can reach the brokers (or you already use a bastion host), run `kcp scan clusters` as described in [Getting started](getting-started.md#31-clusters).

`--via-lambda` is for the MSK source type only.

## Run the scan

Run [`kcp discover`](command-reference/discover.md) first, so that `kcp-state.json` and `msk-credentials.yaml` exist. Leave exactly one authentication method enabled for the cluster in `msk-credentials.yaml`: with several, kcp picks one by its own fixed order, not the file order. Then pass each cluster to scan with `--cluster-arn`:

```shell
kcp scan clusters --source-type msk \
    --state-file kcp-state.json \
    --credentials-file msk-credentials.yaml \
    --via-lambda \
    --cluster-arn arn:aws:kafka:eu-west-1:123456789012:cluster/orders/abcd-1234
```

`--cluster-arn` is required with `--via-lambda`. Repeat the flag, or separate the ARNs with commas, to scan more than one cluster. If any cluster fails, kcp stops and writes nothing, including clusters that already finished in that run. Fix the cause and rerun with all the ARNs, or scan clusters one per run so each finished scan is saved.

## What happens

For each cluster, kcp:

1. Downloads the Lambda code (once per run) and checks its checksum. With `--lambda-zip`, kcp reads that local file instead and does no download or checksum check.
2. Creates the `kcp-lambda-scanner` IAM execution role if it does not exist, and attaches the `AWSLambdaENIManagementAccess` policy to it. The role is kept after the scan.
3. Creates a function named `kcp-scan-<random>` in the cluster's subnets and security groups, and waits for it to become active (usually 1 to 3 minutes while Lambda sets up its network interfaces).
4. Invokes the function. It runs the scan and returns the result.
5. Deletes the function. This also happens when the scan fails or you press Ctrl+C. Pressing Ctrl+C a second time exits at once, without deleting the function: delete it with the command in [If cleanup fails](#if-cleanup-fails). kcp prints the function name (`Deleting Lambda function <name> ...`) and records it in `kcp.log`. Do not delete other `kcp-scan-` functions: they might belong to someone else's running scan. The `kcp-cluster-arn` tag on each function shows which cluster it scans.

After the last cluster, kcp merges the scanned clusters into your state file.

Clusters are scanned one after the other, with one function each.

kcp sends the function only:

- Temporary AWS credentials. If yours are already temporary (SSO, an assumed role), kcp sends them with your permissions, refreshed first when your credential provider supports it. Long-lived access keys are exchanged for temporary ones with `sts:GetSessionToken`. When your credentials report an expiry time, kcp checks them just before the invoke: it refuses them if they expire within 5 minutes and warns if they expire before the function's 15-minute timeout.
- The state and credentials entries of the cluster being scanned. Only the selected auth method is sent. For SASL/SCRAM this includes the username and password from `msk-credentials.yaml`. TLS (client certificate) auth is not supported, and a `ca_cert` on the selected method is rejected. Other clusters' entries are not sent.

The function code is the `kcp-lambda-scanner.zip` asset of the kcp release that matches your kcp version. kcp checks it against `kcp_checksums.txt` from the same release before use. Development builds have no matching release, so pass `--lambda-zip` (see [Overrides](#overrides)). If your kcp release has no `kcp-lambda-scanner.zip` asset, build the zip and pass `--lambda-zip`.

## Network requirements

The function runs in the subnets and security groups you choose. The brokers' security group must allow inbound traffic from the function's security group (or subnets) on the broker port, and the function's security group must allow outbound traffic to the brokers. The scan reads the broker addresses from the state file and signs MSK IAM authentication inside the function, so it makes no AWS API calls from inside the VPC: no NAT gateway or VPC endpoint is needed. The machine you run kcp on needs to reach GitHub to download the release zip, unless you pass `--lambda-zip`.

By default kcp uses the cluster's own subnets and security groups, taken from the state file or from `kafka:DescribeClusterV2`. The brokers' security group must then allow inbound traffic from itself (and outbound to itself, if its egress is restricted) on the broker port for your authentication method (9098 for IAM, 9096 for SASL/SCRAM, 9094 for unauthenticated TLS, 9092 for plaintext). If it does not, use the overrides below. Lambda does not support VPC functions in a few Availability Zones (for example `use1-az3`). If a cluster subnet is in one, pass `--lambda-subnet-ids`. The function always connects to the private broker endpoints, even when public access is turned on.

A function can only be in one VPC, so pass `--lambda-subnet-ids` and `--lambda-security-group-ids` together, from the same VPC. If you pass only one, kcp fills the other with the cluster's own, so that only works when your subnets or security groups are in the cluster's VPC. The overrides apply to a single `--cluster-arn`: scan clusters that need them one per run. For an MSK Serverless cluster with more than one VPC configuration, kcp uses the first one and prints which subnets and security groups it chose. To use another, pass `--lambda-subnet-ids` and `--lambda-security-group-ids`.

## Overrides

| Flag | Purpose |
| :--- | :--- |
| `--lambda-subnet-ids` | Subnets for the function, instead of the cluster's own. |
| `--lambda-security-group-ids` | Security groups for the function, instead of the cluster's own. |
| `--lambda-zip` | Use a local Lambda zip instead of the release asset. Required for development builds. Build it with `make build-lambda-scanner VERSION=<kcp_version>` from a kcp checkout at the same version as your kcp binary, so the returned state matches. It writes `dist/kcp-lambda-scanner.zip` and needs the Go toolchain, Node.js, yarn and `zip` (see `cmd/lambda-scanner/README.md`). |

These flags are only valid together with `--via-lambda`.

## IAM permissions

The permissions below are in addition to those `kcp scan clusters` needs. Your credentials create the function, and the function scans with credentials derived from them, so you also need the Kafka access that a normal scan needs.

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Sid": "LambdaScanExecutionRole",
      "Effect": "Allow",
      "Action": [
        "iam:GetRole",
        "iam:CreateRole",
        "iam:TagRole",
        "iam:PassRole"
      ],
      "Resource": "arn:aws:iam::<AWS ACCOUNT ID>:role/kcp-lambda-scanner"
    },
    {
      "Sid": "LambdaScanAttachENIPolicy",
      "Effect": "Allow",
      "Action": "iam:AttachRolePolicy",
      "Resource": "arn:aws:iam::<AWS ACCOUNT ID>:role/kcp-lambda-scanner",
      "Condition": {
        "ArnEquals": {
          "iam:PolicyARN": "arn:aws:iam::aws:policy/service-role/AWSLambdaENIManagementAccess"
        }
      }
    },
    {
      "Sid": "LambdaScanFunction",
      "Effect": "Allow",
      "Action": [
        "lambda:CreateFunction",
        "lambda:TagResource",
        "lambda:GetFunction",
        "lambda:InvokeFunction",
        "lambda:DeleteFunction"
      ],
      "Resource": "arn:aws:lambda:<AWS REGION>:<AWS ACCOUNT ID>:function:kcp-scan-*"
    },
    {
      "Sid": "LambdaScanNetworking",
      "Effect": "Allow",
      "Action": [
        "ec2:DescribeSecurityGroups",
        "ec2:DescribeSubnets",
        "ec2:DescribeVpcs",
        "kafka:DescribeClusterV2",
        "sts:GetSessionToken"
      ],
      "Resource": "*"
    }
  ]
}
```

`sts:GetSessionToken` is only used with long-lived access keys. `iam:CreateRole` and `iam:TagRole` are only used when the `kcp-lambda-scanner` role does not exist yet. kcp also attaches the policy to an existing role, which repairs a role that an earlier failed scan left without it. If you are not allowed to attach it, kcp uses the existing role as-is without checking it, so it must already have that policy. An administrator can create it in advance and grant you only `iam:GetRole` and `iam:PassRole` on it. To create it, an administrator runs:

```shell
aws iam create-role --role-name kcp-lambda-scanner \
    --assume-role-policy-document '{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"lambda.amazonaws.com"},"Action":"sts:AssumeRole"}]}'
aws iam attach-role-policy --role-name kcp-lambda-scanner \
    --policy-arn arn:aws:iam::aws:policy/service-role/AWSLambdaENIManagementAccess
```

The [command reference](command-reference/scan/clusters.md) and the `kcp scan clusters --help` output are generated from the code and are the authoritative list. If they differ from this page, use them.

## State file

Only the scanned clusters are updated in `kcp-state.json`. Other clusters are left untouched. If the scan of any cluster fails, the state file is not changed and kcp exits with a non-zero code.

## Logs

The function's `kcp.log` is appended to your local `kcp.log`, and each line is tagged `source=lambda`. Warnings from the scan are also printed to the terminal, as in a local scan, including when the scan succeeds. The returned log is capped at 1 MiB (gzipped and base64-encoded). When it is larger, the newest lines are kept. If the whole response would exceed Lambda's 6 MB limit, the log is left out first, then the per-step log tails and warnings. kcp then says so in its output.

## Limits and unsupported cases

kcp rejects these before it creates anything:

- `--via-lambda` with `--source-type apache-kafka`.
- TLS client-certificate authentication. The certificate files cannot be sent to the function. Enable another authentication method for the cluster in `msk-credentials.yaml`.
- A `ca_cert` on the cluster's authentication method, for the same reason. Remove it for a `--via-lambda` scan.
- `--metrics`.
- The `--skip-*` flags. The function always runs a full scan.
- `--lambda-subnet-ids` or `--lambda-security-group-ids` with more than one `--cluster-arn`.
- Cluster ARNs outside the `aws` partition (for example `aws-cn` or `aws-us-gov`).

Other limits:

- A scan has 15 minutes per cluster, which is the Lambda maximum.
- The function's response must fit in Lambda's 6 MB limit. Large state is compressed.
- Clusters are scanned sequentially, with one function per cluster.

## If cleanup fails

A function in a VPC can stay Pending for a few minutes, and cannot be deleted until it leaves that state, so kcp keeps retrying the delete for up to 3 minutes. If kcp cannot delete the function, it prints the command to delete it by hand and exits with a non-zero code. If every cluster in the run scanned successfully, the result is still saved to the state file. The command looks like this:

```shell
aws lambda delete-function --function-name kcp-scan-<random> --region <region>
```

## The kept IAM role

kcp keeps the `kcp-lambda-scanner` role on purpose. Lambda releases a function's VPC network interfaces some minutes after the function is deleted, and it uses this role to do so. Deleting the role right away would leave those interfaces stranded.

The role has only the `AWSLambdaENIManagementAccess` managed policy. It has no data access, and no CloudWatch log group is created.

The role is shared by every `--via-lambda` scan in the AWS account, in every region. To remove it after everyone in the account has finished scanning, wait at least 20 minutes after the last scan, then run:

```shell
aws iam detach-role-policy --role-name kcp-lambda-scanner \
    --policy-arn arn:aws:iam::aws:policy/service-role/AWSLambdaENIManagementAccess
aws iam delete-role --role-name kcp-lambda-scanner
```

## Related content

- [Getting started](getting-started.md)
- [kcp scan clusters](command-reference/scan/clusters.md)
- [kcp discover](command-reference/discover.md)
