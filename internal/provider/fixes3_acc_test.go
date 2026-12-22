package provider

import (
	"fmt"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/acctest"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

// Acceptance tests for the issues found in the third code review (1.5.1).

// An interface inserted in the middle of the list: no perpetual diff (Zabbix returns it last).
func TestAccHost_interfaceInsertedInMiddle(t *testing.T) {
	host := "tf-acc-ifmid-" + acctest.RandString(8)
	iface := func(typ int, ip string, main bool) string {
		return fmt.Sprintf(`
  interfaces {
    type = %d
    ip   = %q
    main = %t
  }`, typ, ip, main)
	}
	cfg := func(interfaces string) string {
		return testAccProviderConfig() + fmt.Sprintf(`
resource "zabbix_host" "h" {
  name             = %[1]q
  visible_name     = %[1]q
  host_group_names = ["Linux servers"]
%[2]s
}
`, host, interfaces)
	}
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg(iface(1, "10.0.0.1", true) + iface(1, "10.0.0.2", false))},
			{
				// Each step is followed by a plan that must be empty.
				Config: cfg(iface(1, "10.0.0.1", true) + iface(4, "10.0.0.9", true) + iface(1, "10.0.0.2", false)),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("zabbix_host.h", "interfaces.1.type", "4"),
					resource.TestCheckResourceAttr("zabbix_host.h", "interfaces.1.port", "12345"),
				),
			},
		},
	})
}

// An action with a "Trigger" condition (a trigger ID, type 2) is imported without turning the
// trigger ID into a trigger name pattern.
func TestAccAction_importTriggerCondition(t *testing.T) {
	name := "tf-acc-act-trg-" + acctest.RandString(8)
	var actionID string
	cfg := testAccProviderConfig() + fmt.Sprintf(`
data "zabbix_user_group" "admins" {
  name = "Zabbix administrators"
}

resource "zabbix_action" "imported" {
  name              = %q
  user_group_ids    = [data.zabbix_user_group.admins.id]
  trigger_name_like = ["Lampe"]
  subject           = "s"
  message           = "m"
}
`, name)
	resource.Test(t, resource.TestCase{
		PreCheck: func() {
			testAccPreCheck(t)
			var triggers []struct {
				TriggerID string `json:"triggerid"`
			}
			testAccAPI(t, "trigger.get", map[string]any{"output": []string{"triggerid"}, "templated": true, "limit": 1}, &triggers)
			var groups []struct {
				ID string `json:"usrgrpid"`
			}
			testAccAPI(t, "usergroup.get", map[string]any{"output": []string{"usrgrpid"}, "filter": map[string]any{"name": []string{"Zabbix administrators"}}}, &groups)
			var res struct {
				IDs []string `json:"actionids"`
			}
			testAccAPI(t, "action.create", map[string]any{
				"name": name, "eventsource": 0, "esc_period": "1h",
				"filter": map[string]any{"evaltype": 0, "conditions": []map[string]any{
					{"conditiontype": 2, "operator": 0, "value": triggers[0].TriggerID},
					{"conditiontype": 3, "operator": 2, "value": "Lampe"},
				}},
				"operations": []map[string]any{{"operationtype": 0, "opmessage_grp": []map[string]string{{"usrgrpid": groups[0].ID}},
					"opmessage": map[string]any{"default_msg": 0, "subject": "s", "message": "m"}}},
			}, &res)
			actionID = res.IDs[0]
			t.Cleanup(func() {
				var left []any
				testAccAPI(t, "action.get", map[string]any{"actionids": res.IDs, "output": []string{"actionid"}}, &left)
				if len(left) > 0 {
					var ignored any
					testAccAPI(t, "action.delete", res.IDs, &ignored)
				}
			})
		},
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config:            cfg,
				ResourceName:      "zabbix_action.imported",
				ImportState:       true,
				ImportStateIdFunc: func(*terraform.State) (string, error) { return actionID, nil },
				ImportStateCheck: func(states []*terraform.InstanceState) error {
					attrs := states[0].Attributes
					if attrs["trigger_name_like.#"] != "1" || attrs["trigger_name_like.0"] != "Lampe" {
						return fmt.Errorf("trigger_name_like = %v, want [Lampe] only", attrs)
					}
					return nil
				},
			},
		},
	})
}

// A template without `name` in the configuration keeps a visible name set in the Zabbix UI when
// something else changes.
func TestAccTemplate_visibleNameKept(t *testing.T) {
	s := acctest.RandString(8)
	host := "tf-acc-tplname-" + s
	cfg := func(macro string) string {
		return testAccProviderConfig() + fmt.Sprintf(`
data "zabbix_template_group" "templates" {
  name = "Templates"
}

resource "zabbix_template" "t" {
  host           = %q
  host_group_ids = [data.zabbix_template_group.templates.id]
  macros         = { "{$A}" = %q }
}
`, host, macro)
	}
	templateName := func() string {
		var tpls []struct {
			Name string `json:"name"`
		}
		testAccAPI(t, "template.get", map[string]any{"output": []string{"name"}, "filter": map[string]any{"host": []string{host}}}, &tpls)
		return tpls[0].Name
	}
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg("1"), Check: resource.TestCheckResourceAttr("zabbix_template.t", "name", host)},
			{
				// Visible name set in the UI, then the macro changes.
				PreConfig: func() {
					var tpls []struct {
						ID string `json:"templateid"`
					}
					testAccAPI(t, "template.get", map[string]any{"output": []string{"templateid"}, "filter": map[string]any{"host": []string{host}}}, &tpls)
					var ignored any
					testAccAPI(t, "template.update", map[string]any{"templateid": tpls[0].ID, "name": "Nom saisi dans l'UI " + s}, &ignored)
				},
				Config: cfg("2"),
				Check: func(*terraform.State) error {
					if got := templateName(); got != "Nom saisi dans l'UI "+s {
						return fmt.Errorf("visible name = %q in Zabbix, the UI name was overwritten", got)
					}
					return nil
				},
			},
		},
	})
}
