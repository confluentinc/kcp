# Creates one copy of the suite's bidirectional cluster link over a cluster's
# REST API, then sets offset sync on it with the single * LOCAL_MIRROR group
# filter. setup.sh pipes it into the runner pod (python3 - ARGS < this file), so
# the destination credential is read from the pod's env, never an exec argv.
#
# Safe to re-run: an existing link is accepted and its sync configs re-applied.
import argparse
import base64
import json
import os
import sys
import time
import urllib.error
import urllib.request

SYNC_CONFIGS = [
    {"name": "consumer.offset.sync.enable", "value": "true"},
    {"name": "consumer.offset.sync.ms", "value": "5000"},
    {
        "name": "consumer.offset.group.filters",
        "value": json.dumps(
            {"groupFilters": [{"name": "*", "patternType": "LITERAL", "filterType": "INCLUDE", "topicTypes": ["LOCAL_MIRROR"]}]}
        ),
    },
]


def call(method, url, body, auth):
    data = None if body is None else json.dumps(body).encode()
    req = urllib.request.Request(url, data=data, method=method, headers={"Content-Type": "application/json"})
    if auth:
        req.add_header("Authorization", "Basic " + base64.b64encode(auth.encode()).decode())
    try:
        with urllib.request.urlopen(req, timeout=30) as resp:
            return resp.status, resp.read().decode()
    except urllib.error.HTTPError as e:
        return e.code, e.read().decode()
    except (urllib.error.URLError, OSError) as e:
        return 0, str(e)


def main():
    p = argparse.ArgumentParser()
    p.add_argument("--rest", required=True)
    p.add_argument("--cluster-id", required=True)
    p.add_argument("--link", required=True)
    p.add_argument("--remote-cluster-id", required=True)
    p.add_argument("--bootstrap", required=True)
    p.add_argument("--rest-auth", action="store_true", help="basic auth with the destination credential")
    p.add_argument("--remote-sasl-ssl-ca", help="PEM CA file: reach the remote over SASL_SSL with the destination credential")
    a = p.parse_args()

    user, password = os.environ["KCP_RS_DEST_SASL_USER"], os.environ["KCP_RS_DEST_SASL_PASSWORD"]
    auth = f"{user}:{password}" if a.rest_auth else ""
    link_url = f"{a.rest}/kafka/v3/clusters/{a.cluster_id}/links"

    configs = [
        {"name": "link.mode", "value": "BIDIRECTIONAL"},
        {"name": "bootstrap.servers", "value": a.bootstrap},
    ]
    if a.remote_sasl_ssl_ca:
        with open(a.remote_sasl_ssl_ca) as f:
            ca = f.read().strip()
        configs += [
            {"name": "security.protocol", "value": "SASL_SSL"},
            {"name": "sasl.mechanism", "value": "PLAIN"},
            {
                "name": "sasl.jaas.config",
                "value": f'org.apache.kafka.common.security.plain.PlainLoginModule required username="{user}" password="{password}";',
            },
            {"name": "ssl.truststore.type", "value": "PEM"},
            {"name": "ssl.truststore.certificates", "value": ca},
        ]

    code, body = call("POST", f"{link_url}?link_name={a.link}", {"remote_cluster_id": a.remote_cluster_id, "configs": configs}, auth)
    # cp-server answers an existing link with 400 "already exists".
    if code not in (200, 201, 204, 409) and not (code == 400 and "already exists" in body.lower()):
        sys.exit(f"FATAL: creating link {a.link} on {a.cluster_id}: HTTP {code}: {body}")

    # Creation is asynchronous: wait until the link answers on this cluster.
    for _ in range(60):
        code, body = call("GET", f"{link_url}/{a.link}", None, auth)
        if code == 200:
            break
        time.sleep(2)
    else:
        sys.exit(f"FATAL: link {a.link} never became queryable on {a.cluster_id}: HTTP {code}: {body}")

    code, body = call("PUT", f"{link_url}/{a.link}/configs:alter", {"data": SYNC_CONFIGS}, auth)
    if code not in (200, 204):
        sys.exit(f"FATAL: setting offset sync on {a.link} on {a.cluster_id}: HTTP {code}: {body}")
    print(f"link {a.link} on {a.cluster_id}: bidirectional, offset sync on, * LOCAL_MIRROR filter")


main()
