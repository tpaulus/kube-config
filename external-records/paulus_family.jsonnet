// DNS records for paulus.family
// Ported from terraform-cloudflare/paulus_family.tf
local ep = import 'lib/dns_endpoint.libsonnet';
local fastmail = import 'lib/fastmail.libsonnet';
local sesDns = import 'lib/ses_dns.libsonnet';

local zone = 'paulus.family';
local namespace = 'external-records';

ep.new('paulus-family', namespace,
  fastmail.endpoints(
    zone,
    allowedSenders=['include:spf.mtasv.net', 'include:amazonses.com'],
    createWildcardMxRecords=true,
    createClientConfigurationRecords=false,
  )
  +
  sesDns.endpoints(
    zone,
    dkimIds=[
      'mzzdvccahe4enieo5mmax3dn22jmlufi',
      'janxtfwcik2kxqccktj2ai2dygiewrng',
      'ppobdartlof6najrwctsjkuj4cfgwvnc',
    ],
    mailFromSubdomain='ses-bounces',
  )
  +
  [
    // Postmark DKIM key (Pirateship)
    ep.endpoint('20240619041211pm._domainkey.' + zone, 'TXT', ['k=rsa; p=MIGfMA0GCSqGSIb3DQEBAQUAA4GNADCBiQKBgQDNQxj6/H4/+X1gbz0khrP5c+LI7JMZNW/FC4laAJsuLThYh48ENFDH/6lW5MmjDdQcERbDYF6qm9bLmUjZzKkrXRQsPigf9+VSufKE4OU5QeT8zGZ/JdDKfHQLvIT6rqXgmPTd/7/SADQ6NSZSBN5NP30/z85EcEEJGzhD4FypVwIDAQAB']),
    // Postmark bounce handling CNAME
    ep.endpoint('pm-bounces.' + zone, 'CNAME', ['pm.mtasv.net']),

    // VPN CNAME
    ep.endpoint('lfp-vpn.it.' + zone, 'CNAME', ['lfp.it.paulus.family']),
  ]
)
