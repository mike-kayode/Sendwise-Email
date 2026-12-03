kumomta_webhook_sign_file() {
  local secret="$1"
  local timestamp="$2"
  local body_file="$3"
  local signed_payload_file="$4"

  printf '%s.' "$timestamp" > "$signed_payload_file" || return
  cat "$body_file" >> "$signed_payload_file" || return
  openssl dgst -sha256 -hmac "$secret" "$signed_payload_file" 2>/dev/null |
    awk '{print $NF}'
}
