// Generates DNSEndpoint spec.endpoints for AWS SES domain verification.
// Mirrors the terraform-cloudflare //modules/ses_dns module.
local ep = import 'dns_endpoint.libsonnet';

{
  endpoints(zone, dkimIds, txtVerification=[], mailFromSubdomain=null):: (
    // SES DKIM CNAME records
    [
      ep.endpoint('%s._domainkey.%s' % [id, zone], 'CNAME', ['%s.dkim.amazonses.com' % id])
      for id in dkimIds
    ]
    +
    // SES domain verification TXT records (multiple values → multiple targets)
    (if std.length(txtVerification) > 0 then
      [ep.endpoint('_amazonses.' + zone, 'TXT', txtVerification)]
    else [])
    +
    (if mailFromSubdomain != null then [
      ep.endpoint(mailFromSubdomain + '.' + zone, 'MX', ['10 feedback-smtp.us-west-2.amazonses.com']),
      ep.endpoint(mailFromSubdomain + '.' + zone, 'TXT', ['v=spf1 include:amazonses.com ~all']),
    ] else [])
  ),
}
