# Cloudflare IP ranges

`ips-v4` and `ips-v6` are copies of <https://www.cloudflare.com/ips-v4> and <https://www.cloudflare.com/ips-v6>. The chart's `networkPolicy.cloudflareIpRanges` default must list exactly these ranges; `internal/docsdrift` fails when the two differ.

To refresh both files:

```bash
curl --fail --silent https://www.cloudflare.com/ips-v4 --output hack/cloudflare-ips/ips-v4
curl --fail --silent https://www.cloudflare.com/ips-v6 --output hack/cloudflare-ips/ips-v6
```

Then update `networkPolicy.cloudflareIpRanges` in `charts/cloudflare-tunnel-gateway-controller/values.yaml` to match and run `make helm-docs`.
