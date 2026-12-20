# Device certificate enrollment

The enrollment page is `https://otg.it.paulus.family`. It is intentionally
unauthenticated and accepts IPv4 clients in `10.0.0.0/8`. A PTR lookup against
OPNsense at `10.0.1.1` prefills the device name (the first hostname label),
which the user can edit before requesting a certificate.

The hostname, listen address, permitted client and proxy networks, and DNS
server are configurable with `HOST_NAME`, `LISTEN_ADDRESS`, `LOCAL_NETWORK`,
`TRUSTED_PROXY_NETWORK`, and `DNS_SERVER`. `CERTIFICATE_DURATION` and
`ISSUER_NAMESPACE` configure signed certificate requests. `CA_OPTIONS` is a
required JSON array of objects with `name`, `issuer`, `organization`, and
optional IPv4 `network` fields. The most specific matching network selects the
default; clients outside all configured networks must choose explicitly. Users
can select either CA regardless of their network. Deployment values are in `k8s/enrollment.yaml`;
the default certificate duration is 2.5 years. Traefik entrypoint selection
and internal-only access are handled by the border router rather than ingress
annotations or middleware.

The app requests a client-auth certificate from the selected cert-manager Issuer
in `traefik`. It never mounts or reads the CA
private key. It checks the signed certificate against the CA returned by
cert-manager and reissues when needed to keep the lifetime within that CA's
expiration. CertificateRequests are deleted after use. The issued PKCS#12 data
and password are carried in the response form so downloads do not depend on
server-side session state.

Download the `.p12` and use the displayed password to import it into apps. On an
iPhone or iPad, download the ZIP and open it in Files to extract the `.p12`,
then select that file in Immich's SSL client certificate settings and enter the
displayed password. For Safari, download the profile, then open Settings and
install it. Safari can select the installed identity for sites requesting a
client certificate. The profile contains the same private key and its password;
treat all downloads as credentials. They do not automatically renew. CA rotation
changes the trust anchor and requires issuing new client certificates.

## Deployment prerequisites

- The deployment references `ghcr.io/tpaulus/certificate-enrollment:main`. An
  image must be published and accessible to the cluster before the Argo CD
  application can become healthy. The image workflow uses Docker's GitHub
  Actions to publish on pushes to `main`; ensure the GHCR package is public or
  configure image pull credentials.
  Renovate pins the digest once the image is available and updates it without a
  release-age delay. The resulting manifest change triggers an Argo CD rollout;
  publishing a new image alone does not restart existing pods.
- Internal DNS must resolve the enrollment hostname to the appropriate Traefik
  listener. Verify internal DNS, border-router access restrictions, and the TLS
  certificate from a client before enrolling.
- Source IP preservation is essential. Traefik's load balancer uses
  `externalTrafficPolicy: Local`; confirm Traefik sees the real client IP and
  strips untrusted forwarded headers. The app trusts the last forwarded address
  only from `10.42.0.0/16`, and the NetworkPolicy must be enforced so only
  Traefik pods can reach it. Test that an external client and a direct pod
  connection cannot issue a certificate before considering the service ready.
- The cert-manager built-in approver must approve requests for this Issuer. The
  service account can create and delete CertificateRequests in `traefik`; a
  compromised app can request certificates through the issuer.
- The protected Traefik entrypoint trusts both CAs. The SSO endpoint trusts
  only the Paulus CA, so Carr certificates cannot be used there. Network
  defaults are convenience only, not authorization boundaries.

## Security and SSO

Any allowed client can enroll without authentication, including requesting an
existing device's CN when reverse DNS does not supply a name. Because
`simple-idp` maps specific CNs to users, that can impersonate an SSO user. New
CNs do not automatically receive an SSO identity; update existing SSO mappings
separately when desired. mTLS is an additional access control, not a substitute
for maintaining the exposed services.
