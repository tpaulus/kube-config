// DNS records for carrfam.net
local ep = import 'lib/dns_endpoint.libsonnet';
local fastmail = import 'lib/fastmail.libsonnet';
local sesDns = import 'lib/ses_dns.libsonnet';

local zone = 'carrfam.net';
local namespace = 'external-records';

ep.new('carrfam-net', namespace,
  fastmail.endpoints(
    zone,
    allowedSenders=['include:amazonses.com'],
    createClientConfigurationRecords=true,
  )
  +
  sesDns.endpoints(
    zone,
    dkimIds=[
      'ocjrdn2ys4cf2q4cxdduej4zodrnkkhl',
      'iotqats6cbnhx74pm34q5h4crjfafzyo',
      '22qficulm6g4m4n5yzivcjesiimifqca',
    ],
    mailFromSubdomain='ses-bounces',
  )
  +
  [
    ep.endpoint('photos.' + zone, 'CNAME', ['vista.carrfam.net']),
    ep.endpoint(zone, 'TXT', ['hibp-verify=dweb_d6f5nhsknbfb4gqkcusohyh5'])
  ]
)
