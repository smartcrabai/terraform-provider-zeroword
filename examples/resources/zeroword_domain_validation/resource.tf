# zeroword_domain.login and the ownership TXT record
# (cloudflare_dns_record.zeroword_login) are in the zeroword_domain example.

resource "cloudflare_dns_record" "zeroword_login_cname" {
  zone_id = var.cloudflare_zone_id
  name    = zeroword_domain.login.hostname
  type    = "CNAME"
  content = "saas-fallback.zeroword.smartcrab.ai"
  proxied = false
  ttl     = 300
}

resource "zeroword_domain_validation" "login" {
  domain_id = zeroword_domain.login.id
  timeout   = "20m"

  depends_on = [
    cloudflare_dns_record.zeroword_login,
    cloudflare_dns_record.zeroword_login_cname,
  ]
}
