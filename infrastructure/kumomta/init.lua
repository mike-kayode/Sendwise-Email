local kumo = require 'kumo'
local log_hooks = require 'policy-extras.log_hooks'
local dkim_sign = require 'policy-extras.dkim_sign'
local shaping = require 'policy-extras.shaping'

local function required_env(name)
  local value = os.getenv(name)
  if not value or value == '' then
    error(name .. ' must be configured')
  end
  return value
end

local function read_secret(path)
  local file, err = io.open(path, 'r')
  if not file then
    error('cannot read required KumoMTA secret file')
  end
  local value = file:read('*a')
  file:close()
  value = value:gsub('%s+$', '')
  if #value < 32 then
    error('KumoMTA secret must contain at least 32 characters')
  end
  return value
end

local inject_token = read_secret('/run/secrets/kumomta_inject_token')
local webhook_secret = read_secret('/run/secrets/kumomta_webhook_secret')
local ipv6_source = required_env('KUMOMTA_EGRESS_IPV6_SOURCE')
local ipv4_source = os.getenv('KUMOMTA_EGRESS_IPV4_SOURCE') or ''
local ipv4_fallback_enabled =
  (os.getenv('KUMOMTA_IPV4_FALLBACK_ENABLED') or 'true'):lower() == 'true'
local webhook_url = required_env('KUMOMTA_WEBHOOK_URL')
local dkim_config = required_env('KUMOMTA_DKIM_CONFIG')
local tls_certificate = required_env('KUMOMTA_INJECT_TLS_CERT_FILE')
local tls_private_key = required_env('KUMOMTA_INJECT_TLS_KEY_FILE')
local shaping_path = '/opt/kumomta/etc/policy/shaping.toml'

if not ipv6_source:find(':', 1, true) then
  error('KUMOMTA_EGRESS_IPV6_SOURCE must be an IPv6 literal')
end
if ipv4_source ~= '' and ipv4_source:find(':', 1, true) then
  error('KUMOMTA_EGRESS_IPV4_SOURCE must be an IPv4 literal')
end

local sources = {
  kumomta_ipv6 = ipv6_source,
}
if ipv4_source ~= '' then
  sources.kumomta_ipv4 = ipv4_source
end

local dkim_signer = dkim_sign:setup { dkim_config }
-- Shaping TOML and provider-match fields follow the community helper guide:
-- https://docs.kumomta.com/userguide/trafficshaping/shapingfiles/
local get_shaping_config = shaping:setup { shaping_path }
local event_types = {
  Reception = true,
  Delivery = true,
  TransientFailure = true,
  Delayed = true,
  Bounce = true,
  AdminBounce = true,
  OOB = true,
  Expiration = true,
  Feedback = true,
}

-- HTTP injection fields and recipient metadata are documented at:
-- https://docs.kumomta.com/reference/http/kumod/api_inject_v1_post/
-- https://docs.kumomta.com/reference/http/kumod/schemas/Recipient/
-- Listener authentication follows:
-- https://docs.kumomta.com/reference/events/http_server_validate_auth_basic/
kumo.on('http_server_validate_auth_basic', function(user, password)
  return user == 'sendwise' and password == inject_token
end)

-- The source and pool names map to host-assigned addresses. Kumo's source,
-- pool, queue, and family-specific path fields are documented at:
-- https://docs.kumomta.com/reference/events/get_egress_source/
-- https://docs.kumomta.com/reference/events/get_egress_pool/
-- https://docs.kumomta.com/reference/kumo/make_egress_source/
-- https://docs.kumomta.com/reference/kumo/make_egress_pool/
-- https://docs.kumomta.com/reference/events/get_queue_config/
-- https://docs.kumomta.com/reference/kumo/make_queue_config/
-- https://docs.kumomta.com/reference/events/get_egress_path_config/
-- https://docs.kumomta.com/reference/kumo/make_egress_path/
-- https://docs.kumomta.com/reference/kumo/make_egress_path/ip_lookup_strategy/
-- https://docs.kumomta.com/reference/kumo/make_egress_path/additional_source_selection_rates/
kumo.on('get_egress_source', function(source_name)
  local address = sources[source_name]
  if not address then
    error('unknown KumoMTA egress source')
  end
  return kumo.make_egress_source {
    name = source_name,
    source_address = address,
  }
end)

kumo.on('get_egress_pool', function(pool_name)
  if pool_name == 'kumomta_ipv6_pool' then
    return kumo.make_egress_pool {
      name = pool_name,
      entries = { { name = 'kumomta_ipv6' } },
    }
  end
  if pool_name == 'kumomta_ipv4_pool' and ipv4_fallback_enabled and ipv4_source ~= '' then
    return kumo.make_egress_pool {
      name = pool_name,
      entries = { { name = 'kumomta_ipv4' } },
    }
  end
  error('requested KumoMTA egress pool is not configured')
end)

local function recipient_has_ipv6_mx(target_domain)
  local mx = kumo.dns.lookup_mx(target_domain)
  if #mx.hosts == 0 then
    error('recipient domain has no resolvable MX hosts')
  end
  for _, host in ipairs(mx.hosts) do
    local addresses = kumo.dns.lookup_addr(host)
    if #addresses == 0 then
      error('recipient MX address lookup returned no addresses')
    end
    for _, address in ipairs(addresses) do
      if address:find(':', 1, true) then
        return true
      end
    end
  end
  return false
end

-- lookup_mx and lookup_addr return the documented MX-host/address structures:
-- https://docs.kumomta.com/reference/kumo.dns/lookup_mx/
-- https://docs.kumomta.com/reference/kumo.dns/lookup_addr/
kumo.on('get_queue_config', function(domain, tenant, campaign, routing_domain)
  if domain == 'sendwise_kumo_events.log_hook' then
    return kumo.make_queue_config {
      retry_interval = '1m',
      max_retry_interval = '20m',
    }
  end

  local target_domain = routing_domain
  if not target_domain or target_domain == '' then
    target_domain = domain
  end
  local pool
  if recipient_has_ipv6_mx(target_domain) then
    pool = 'kumomta_ipv6_pool'
  elseif ipv4_fallback_enabled and ipv4_source ~= '' then
    pool = 'kumomta_ipv4_pool'
  else
    error('recipient MX has no IPv6 address and the IPv4 fallback is unavailable')
  end
  return kumo.make_queue_config {
    egress_pool = pool,
    retry_interval = '1m',
    max_retry_interval = '20m',
  }
end)

kumo.on('get_egress_path_config', function(domain, egress_source, site_name)
  local params = get_shaping_config(domain, egress_source, site_name, true)
  params.ip_lookup_strategy =
    egress_source == 'kumomta_ipv6' and 'Ipv6Only' or 'Ipv4Only'
  if egress_source == 'kumomta_ipv4' then
    -- This cross-site source-selection limit caps the IPv4 fallback globally.
    -- https://docs.kumomta.com/reference/kumo/make_egress_path/additional_source_selection_rates/
    params.additional_source_selection_rates = params.additional_source_selection_rates or {}
    params.additional_source_selection_rates['sendwise-ipv4-fallback'] =
      '4/min,max_burst=1'
  end
  return kumo.make_egress_path(params)
end)

-- Kumo's DKIM helper signs the generated RFC822 message before it is queued.
-- Selector and key-file configuration follow:
-- https://docs.kumomta.com/userguide/configuration/dkim/
kumo.on('http_message_generated', function(msg)
  dkim_signer(msg)
end)

-- The official log_hooks helper provides durable, retrying webhook queues.
-- The batch and log_parameters fields are documented at:
-- https://docs.kumomta.com/userguide/operation/webhooks/
-- https://docs.kumomta.com/reference/kumo/configure_log_hook/
-- https://docs.kumomta.com/reference/kumo.digest/hmac_sha256/
log_hooks:new {
  name = 'sendwise_kumo_events',
  batch_size = 25,
  max_batch_latency = '5s',
  log_parameters = {
    meta = { 'extra' },
  },
  queue_config = {
    retry_interval = '1m',
    max_retry_interval = '20m',
  },
  filter = function(msg)
    local record = msg:get_meta('log_record')
    return not event_types[record.type]
  end,
  constructor = function()
    local connection = {}
    local client = kumo.http.build_client {
      timeout = '10s',
      pool_idle_timeout = '30s',
    }

    function connection:send_batch(messages)
      local records = {}
      for _, message in ipairs(messages) do
        table.insert(records, message:get_meta('log_record'))
      end
      local body = kumo.serde.json_encode(records)
      local timestamp = tostring(os.time())
      local signature = kumo.digest.hmac_sha256(
        { key_data = webhook_secret },
        timestamp .. '.' .. body
      ).hex
      local response = client
        :post(webhook_url)
        :header('Content-Type', 'application/json')
        :header('X-Webhook-Signature', 't=' .. timestamp .. ', v1=' .. signature)
        :body(body)
        :send()

      local disposition = string.format(
        '%d %s',
        response:status_code(),
        response:status_reason()
      )
      if response:status_is_success() then
        return disposition
      end
      kumo.reject(400, disposition)
    end

    function connection:close()
      client:close()
    end

    return connection
  end,
}

kumo.on('init', function()
  kumo.define_spool {
    name = 'data',
    path = '/var/lib/kumomta/data',
  }
  kumo.define_spool {
    name = 'meta',
    path = '/var/lib/kumomta/meta',
  }

  -- Listener fields follow:
  -- https://docs.kumomta.com/reference/kumo/start_http_listener/
  -- https://docs.kumomta.com/reference/kumo/start_http_listener/listen/
  -- https://docs.kumomta.com/reference/kumo/start_http_listener/use_tls/
  -- https://docs.kumomta.com/reference/kumo/start_http_listener/tls_certificate/
  -- https://docs.kumomta.com/reference/kumo/start_http_listener/tls_private_key/
  -- The only listener is the authenticated HTTP injection/metrics API.
  -- KumoMTA does not bind or accept public SMTP port 25.
  kumo.start_http_listener {
    listen = required_env('KUMOMTA_INJECT_LISTEN'),
    use_tls = true,
    tls_certificate = tls_certificate,
    tls_private_key = tls_private_key,
  }
end)
