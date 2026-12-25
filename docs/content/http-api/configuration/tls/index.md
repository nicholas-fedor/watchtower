---
title: TLS
weight: 3
---
The HTTP API doesn't use encryption by default. To serve it over HTTPS, set both of these configuration options to PEM files inside the container:

- [`http-api-tls-cert`](../../../configuration/http-api/#http-api-tls-certificate)
- [`http-api-tls-key`](../../../configuration/http-api/#http-api-tls-key)

Use a certificate from an authority that your clients trust, such as [Let's Encrypt](https://letsencrypt.org/) or your organization's own. Its host names must match the address that clients use. For a test, create a self-signed certificate in a `certs` directory next to your Compose file:

```bash
mkdir -p certs
openssl req -x509 -newkey rsa:2048 -nodes -sha256 -days 365 \
  -keyout certs/watchtower.key -out certs/watchtower.crt \
  -subj "/CN=watchtower.example.com" -addext "subjectAltName=DNS:watchtower.example.com"
```

Then mount the directory that has the certificate and the key into Watchtower:

```yaml {filename="docker-compose.yml"}
services:
    watchtower:
        image: nickfedor/watchtower:latest
        volumes:
            - /var/run/docker.sock:/var/run/docker.sock
            - ./certs:/certs:ro
        environment:
            - WATCHTOWER_HTTP_API_ENDPOINTS=metrics
            - WATCHTOWER_HTTP_API_TOKEN=API_TOKEN
            - WATCHTOWER_HTTP_API_TLS_CERT=/certs/watchtower.crt
            - WATCHTOWER_HTTP_API_TLS_KEY=/certs/watchtower.key
        ports:
            - "8080:8080"
        restart: unless-stopped
```

Replace *`API_TOKEN`* with the token that clients must send to the HTTP API.

- The port stays the same. Every endpoint uses HTTPS, including the health probes.
- Restart Watchtower after you renew the certificate.
