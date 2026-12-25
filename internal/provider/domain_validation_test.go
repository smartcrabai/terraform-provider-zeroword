package provider

import (
	"fmt"
	"regexp"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
)

// These tests need the fake API: a real domain only becomes active with DNS
// records that the acceptance environment does not manage.
func setupDomainValidation(t *testing.T) (*fakeAPI, func(timeout string) string) {
	t.Helper()
	fake, workspaceID := setup(t)
	if fake == nil {
		t.Skip("needs real DNS records")
	}
	return fake, func(timeout string) string {
		return baseConfig(workspaceID, "validation") + fmt.Sprintf(`
resource "zeroword_domain" "login" {
  environment_id = zeroword_environment.staging.id
  hostname       = "login.tfacc-zeroword.example"
}

resource "zeroword_domain_validation" "login" {
  domain_id = zeroword_domain.login.id
  timeout   = %q
  interval  = "10ms"
}
`, timeout)
	}
}

func TestDomainValidation(t *testing.T) {
	fake, config := setupDomainValidation(t)
	// A rate limit and two pending answers come before active.
	fake.rateLimitedRetries, fake.retriesBeforeActive = 1, 2
	resource.Test(t, testCase(t,
		resource.TestStep{
			Config: config("1m"),
			Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttr("zeroword_domain_validation.login", "status", "active"),
				resource.TestCheckResourceAttrPair("zeroword_domain_validation.login", "id", "zeroword_domain.login", "id"),
			),
		},
		resource.TestStep{
			// Changing the timeout does not validate again.
			Config: config("2m"),
			ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
				plancheck.ExpectResourceAction("zeroword_domain_validation.login", plancheck.ResourceActionUpdate),
			}},
			Check: resource.TestCheckResourceAttr("zeroword_domain_validation.login", "status", "active"),
		},
		resource.TestStep{
			ResourceName:            "zeroword_domain_validation.login",
			ImportState:             true,
			ImportStateVerify:       true,
			ImportStateVerifyIgnore: []string{"timeout", "interval"},
		},
		resource.TestStep{
			// A domain that left active outside Terraform is validated again.
			PreConfig: func() {
				fake.update(newestOf(fake, "dom"), func(o object) { o["status"] = "moved" })
			},
			Config: config("2m"),
			ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
				plancheck.ExpectResourceAction("zeroword_domain_validation.login", plancheck.ResourceActionCreate),
			}},
			Check: resource.TestCheckResourceAttr("zeroword_domain_validation.login", "status", "active"),
		},
	))
}

func TestDomainValidationTimeout(t *testing.T) {
	for name, tc := range map[string]struct {
		arrange func(*fakeAPI)
		want    string
	}{
		"TXT record missing": {
			func(f *fakeAPI) { f.txtMissing = true },
			`(?s)status\s+"pending".*TXT\s+record\s+was\s+not\s+found.*_zeroword\.login`,
		},
		"CNAME or certificate pending": {
			func(f *fakeAPI) { f.retriesBeforeActive = 1 << 30 },
			`(?s)Ownership\s+is\s+verified.*CNAME`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			fake, config := setupDomainValidation(t)
			tc.arrange(fake)
			resource.Test(t, testCase(t, resource.TestStep{
				Config:      config("200ms"),
				ExpectError: regexp.MustCompile(tc.want),
			}))
		})
	}
}

func TestDomainValidationInvalidDuration(t *testing.T) {
	_, config := setupDomainValidation(t)
	resource.Test(t, testCase(t, resource.TestStep{
		Config:      config("0s"),
		ExpectError: regexp.MustCompile(`must\s+be\s+positive`),
	}))
}
