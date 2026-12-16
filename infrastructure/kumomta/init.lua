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
local ipv4_source = required_env('KUMOMTA_EGRESS_IPV4_SOURCE')
local ipv6_source = os.getenv('KUMOMTA_EGRESS_IPV6_SOURCE') or ''
local prefer_ipv6 = os.getenv('KUMOMTA_PREFER_IPV6') == 'true'
local global_messages_per_minute = tonumber(os.getenv('KUMOMTA_GLOBAL_MESSAGES_PER_MINUTE') or '5')
if not global_messages_per_minute or global_messages_per_minute < 1 or global_messages_per_minute % 1 ~= 0 then
  error('KUMOMTA_GLOBAL_MESSAGES_PER_MINUTE must be a positive integer')
end
global_messages_per_minute = math.floor(global_messages_per_minute)
local global_message_rate = tostring(global_messages_per_minute) .. '/min'
local webhook_url = required_env('KUMOMTA_WEBHOOK_URL')
local dkim_config = required_env('KUMOMTA_DKIM_CONFIG')
local tls_certificate = required_env('KUMOMTA_INJECT_TLS_CERT_FILE')
local tls_private_key = required_env('KUMOMTA_INJECT_TLS_KEY_FILE')
local shaping_path = '/opt/kumomta/etc/policy/shaping.toml'

local function is_ipv4(value)
  if not value:match('^%d+%.%d+%.%d+%.%d+$') then
    return false
  end
  local count = 0
  for octet in value:gmatch('[^.]+') do
    local number = tonumber(octet)
    if not number or number < 0 or number > 255 or number % 1 ~= 0 then
      return false
    end
    count = count + 1
  end
  return count == 4
end

if not is_ipv4(ipv4_source) then
  error('KUMOMTA_EGRESS_IPV4_SOURCE must be an IPv4 literal')
end
if ipv6_source ~= '' and not ipv6_source:find(':', 1, true) then
  error('KUMOMTA_EGRESS_IPV6_SOURCE must be an IPv6 literal when configured')
end

local sources = { kumomta_ipv4 = ipv4_source }
if ipv6_source ~= '' then
  sources.kumomta_ipv6 = ipv6_source
end

local dkim_signer = dkim_sign:setup { dkim_config }
-- Shaping TOML and provider-match fields follow the community helper guide:
-- https://docs.kumomta.com/userguide/trafficshaping/shapingfiles/
local get_shaping_config = shaping:setup { shaping_path }
-- HTTP injection fields and recipient metadata are documented at:
-- https://docs.kumomta.com/reference/http/kumod/api_inject_v1_post/
-- https://docs.kumomta.com/reference/http/kumod/schemas/Recipient/
-- Listener authentication follows:
-- https://docs.kumomta.com/reference/events/http_server_validate_auth_basic/
kumo.on('http_server_validate_auth_basic', function(user, password)
  return user == 'sendwise' and password == inject_token
end)

-- The official log_hooks helper provides durable, retrying webhook queues.
-- The batch and log_parameters fields are documented at:
-- https://docs.kumomta.com/userguide/operation/webhooks/
-- https://docs.kumomta.com/reference/kumo/configure_log_hook/
-- https://docs.kumomta.com/reference/kumo.digest/hmac_sha256/
local forwarded_record_types = {
  Reception = true,
  Delivery = true,
  Bounce = true,
  AdminBounce = true,
  OOB = true,
  Expiration = true,
  Feedback = true,
}

log_hooks:new {
  name = 'sendwise_kumo_events',
  batch_size = 100,
  max_batch_latency = '2s',
  log_parameters = {
    meta = { 'extra' },
    -- configure_log_hook supports the same per_record enable options as local logs.
    -- https://docs.kumomta.com/reference/kumo/configure_log_hook/
    -- https://docs.kumomta.com/reference/kumo/configure_local_logs/per_record/
    per_record = {
      Reception = { enable = true },
      Delivery = { enable = true },
      Bounce = { enable = true },
      AdminBounce = { enable = true },
      OOB = { enable = true },
      Expiration = { enable = true },
      Feedback = { enable = true },
      Any = { enable = false },
    },
  },
  queue_config = {
    -- Kumo expires queued hook messages after three days and logs Expiration;
    -- this bounds how long webhook outages retain the original records.
    max_age = '3 days',
    retry_interval = '1m',
    max_retry_interval = '20m',
  },
  constructor = function()
    local connection = {}
    local client = kumo.http.build_client {
      timeout = '10s',
      pool_idle_timeout = '30s',
    }

    function connection:send_batch(messages)
      local records = {}
      for _, message in ipairs(messages) do
        local record = message:get_meta('log_record')
        if record and forwarded_record_types[record.type] then
          table.insert(records, record)
        end
      end
      if #records == 0 then
        -- A successful disposition consumes filtered records without a webhook retry.
        return 'filtered non-actionable KumoMTA log records'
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
  if pool_name == 'kumomta_ipv6_pool' and ipv6_source ~= '' then
    return kumo.make_egress_pool {
      name = pool_name,
      entries = { { name = 'kumomta_ipv6' } },
    }
  end
  if pool_name == 'kumomta_ipv4_pool' then
    return kumo.make_egress_pool {
      name = pool_name,
      entries = { { name = 'kumomta_ipv4' } },
    }
  end
  error('requested KumoMTA egress pool is not configured')
end)

local function recipient_has_ip_family_mx(target_domain, family)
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
      local is_ipv6 = address:find(':', 1, true) ~= nil
      if (family == 'ipv6' and is_ipv6) or (family == 'ipv4' and not is_ipv6) then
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
  local target_domain = routing_domain
  if not target_domain or target_domain == '' then
    target_domain = domain
  end
  local pool
  if prefer_ipv6 and ipv6_source ~= '' and recipient_has_ip_family_mx(target_domain, 'ipv6') then
    pool = 'kumomta_ipv6_pool'
  elseif recipient_has_ip_family_mx(target_domain, 'ipv4') then
    pool = 'kumomta_ipv4_pool'
  elseif ipv6_source ~= '' and recipient_has_ip_family_mx(target_domain, 'ipv6') then
    pool = 'kumomta_ipv6_pool'
  else
    error('recipient MX has no address in a configured KumoMTA egress family')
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
  -- The worker also enforces this limit with a shared PostgreSQL reservation,
  -- so the host-wide cap applies across destination sites and worker replicas.
  params.max_message_rate = global_message_rate
  return kumo.make_egress_path(params)
end)

-- Kumo's DKIM helper signs the generated RFC822 message before it is queued.
-- Selector and key-file configuration follow:
-- https://docs.kumomta.com/userguide/configuration/dkim/
kumo.on('http_message_generated', function(msg)
  local extra = msg:get_meta('extra')
  if extra and extra.campaign_id then
    msg:set_meta('campaign', tostring(extra.campaign_id))
  end
  dkim_signer(msg)
end)

kumo.on('init', function()
  kumo.define_spool {
    name = 'data',
    path = '/var/lib/kumomta/data',
  }
  kumo.define_spool {
    name = 'meta',
    path = '/var/lib/kumomta/meta',
  }

  kumo.configure_local_logs {
    log_dir = '/var/log/kumomta',
    max_file_size = 268435456,
    max_segment_duration = '6h',
    compression_level = 3,
    per_record = {
      Delivery = { enable = true },
      Bounce = { enable = true },
      TransientFailure = { enable = true },
      Delayed = { enable = true },
      Any = { enable = false },
    },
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
