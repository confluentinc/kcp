Only required for `--source-type msk`. Apache Kafka scans use credentials from the credentials file, not AWS IAM.

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Sid": "MSKClusterKafkaAccess",
      "Effect": "Allow",
      "Action": [
        "kafka-cluster:Connect",
        "kafka-cluster:DescribeCluster",
        "kafka-cluster:DescribeClusterDynamicConfiguration",
        "kafka-cluster:DescribeGroup",
        "kafka-cluster:DescribeTopic"
      ],
      "Resource": [
        "arn:aws:kafka:<AWS REGION>:<AWS ACCOUNT ID>:topic/<MSK CLUSTER NAME>/<MSK CLUSTER ID>/*",
        "arn:aws:kafka:<AWS REGION>:<AWS ACCOUNT ID>:group/<MSK CLUSTER NAME>/<MSK CLUSTER ID>/*",
        "arn:aws:kafka:<AWS REGION>:<AWS ACCOUNT ID>:cluster/<MSK CLUSTER NAME>/<MSK CLUSTER ID>"
      ]
    }
  ]
}
```


Additionally required for `--via-lambda`. The caller's credentials create the function. The Lambda runs the scan with temporary credentials derived from them, so the caller also needs the Kafka access above. `sts:GetSessionToken` is only used with long-lived access keys. The `kcp-lambda-scanner` execution role is created on first use and kept (deleting it right after the function strands the function's VPC network interfaces). It only has `AWSLambdaENIManagementAccess`, so no CloudWatch log group is created.

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Sid": "LambdaScanExecutionRole",
      "Effect": "Allow",
      "Action": [
        "iam:CreateRole",
        "iam:GetRole",
        "iam:PassRole",
        "iam:TagRole"
      ],
      "Resource": "arn:aws:iam::<AWS ACCOUNT ID>:role/kcp-lambda-scanner"
    },
    {
      "Sid": "LambdaScanAttachENIPolicy",
      "Effect": "Allow",
      "Action": [
        "iam:AttachRolePolicy"
      ],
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
        "lambda:DeleteFunction",
        "lambda:GetFunction",
        "lambda:InvokeFunction",
        "lambda:TagResource"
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
