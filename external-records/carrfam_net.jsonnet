// DNS records for carrfam.net
local ep = import 'lib/dns_endpoint.libsonnet';
local fastmail = import 'lib/fastmail.libsonnet';

local zone = 'carrfam.net';
local namespace = 'external-records';

ep.new('carrfam-net', namespace,
  fastmail.endpoints(
    zone,
    createClientConfigurationRecords=true,
  )
)
