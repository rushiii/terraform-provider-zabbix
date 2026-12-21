package provider

import (
	"fmt"
	"os"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/acctest"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

// Acceptance tests for the issues found in the second code review (1.5.0).

// testAccItemHost is a host with an agent and an SNMP interface, to attach items to.
func testAccItemHost(name string) string {
	return fmt.Sprintf(`
resource "zabbix_host" "h" {
  name             = %[1]q
  visible_name     = %[1]q
  host_group_names = ["Linux servers"]

  interfaces {
    type = 1
    ip   = "10.0.0.1"
  }
  interfaces {
    type = 2
    ip   = "10.0.0.2"
    snmp_details {
      version   = 2
      community = "public"
    }
  }
}
`, name)
}

type accItem struct {
	Delay       string `json:"delay"`
	Trends      string `json:"trends"`
	Units       string `json:"units"`
	InterfaceID string `json:"interfaceid"`
}

func testAccGetItem(t *testing.T, s *terraform.State, res string) accItem {
	var items []accItem
	testAccAPI(t, "item.get", map[string]any{
		"itemids": []string{s.RootModule().Resources[res].Primary.ID},
		"output":  []string{"delay", "trends", "units", "interfaceid"},
	}, &items)
	if len(items) != 1 {
		t.Fatalf("item %s not found", res)
	}
	return items[0]
}

// Agent items get the host's agent interface; trapper items get delay 0; text items get trends 0;
// removing units clears them in Zabbix.
func TestAccItem_typesAndDefaults(t *testing.T) {
	host := "tf-acc-items-" + acctest.RandString(8)
	cfg := func(units string) string {
		return testAccProviderConfig() + testAccItemHost(host) + fmt.Sprintf(`
resource "zabbix_item" "agent" {
  host_id    = zabbix_host.h.id
  name       = "Ping"
  key        = "agent.ping"
  value_type = 3
  %s
}

resource "zabbix_item" "trapper" {
  host_id    = zabbix_host.h.id
  name       = "Trap"
  key        = "trap.value"
  type       = 2
  value_type = 3
}

resource "zabbix_item" "text" {
  host_id    = zabbix_host.h.id
  name       = "Text"
  key        = "trap.text"
  type       = 2
  value_type = 4
}
`, units)
	}
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg(`units = "!h"`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("zabbix_item.agent", "delay", "10m"),
					resource.TestCheckResourceAttr("zabbix_item.agent", "trends", "365d"),
					resource.TestCheckResourceAttr("zabbix_item.trapper", "delay", "0"),
					resource.TestCheckResourceAttr("zabbix_item.text", "trends", "0"),
					func(s *terraform.State) error {
						h := testAccGetHost(t, host)
						agent := testAccGetItem(t, s, "zabbix_item.agent")
						if agent.InterfaceID == "" || agent.InterfaceID == "0" {
							return fmt.Errorf("agent item has no interface (host %s)", h.HostID)
						}
						if agent.Units != "!h" {
							return fmt.Errorf("units = %q", agent.Units)
						}
						return nil
					},
				),
			},
			{
				// Removing units clears them in Zabbix.
				Config: cfg(``),
				Check: func(s *terraform.State) error {
					if u := testAccGetItem(t, s, "zabbix_item.agent").Units; u != "" {
						return fmt.Errorf("units still %q in Zabbix", u)
					}
					return nil
				},
			},
		},
	})
}

// Actions: without any condition, and with an empty user_ids set (no perpetual diff).
func TestAccAction_noConditionEmptySets(t *testing.T) {
	name := "tf-acc-act-" + acctest.RandString(8)
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: testAccProviderConfig() + fmt.Sprintf(`
data "zabbix_user_group" "admins" {
  name = "Zabbix administrators"
}

resource "zabbix_action" "all" {
  name           = "%[1]s-all"
  user_group_ids = [data.zabbix_user_group.admins.id]
  subject        = "s"
  message        = "m"
}

resource "zabbix_action" "empty" {
  name              = "%[1]s-empty"
  user_group_ids    = [data.zabbix_user_group.admins.id]
  user_ids          = []
  host_group_ids    = []
  trigger_name_like = ["Lampe"]
  subject           = "s"
  message           = "m"
}
`, name),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr("zabbix_action.all", "host_group_ids"),
					resource.TestCheckResourceAttr("zabbix_action.empty", "user_ids.#", "0"),
				),
			},
		},
	})
}

// A template in a template group created by the provider.
func TestAccTemplateGroup_basic(t *testing.T) {
	s := acctest.RandString(8)
	cfg := func(group string) string {
		return testAccProviderConfig() + fmt.Sprintf(`
resource "zabbix_template_group" "g" {
  name = %q
}

data "zabbix_template_group" "templates" {
  name = "Templates"
}

resource "zabbix_template" "t" {
  host           = "tf-acc-tg-tpl-%s"
  host_group_ids = [zabbix_template_group.g.id, data.zabbix_template_group.templates.id]
}
`, group, s)
	}
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg("tf-acc-tg-" + s),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("zabbix_template.t", "host_group_ids.#", "2"),
					resource.TestCheckResourceAttr("data.zabbix_template_group.templates", "id", "1"),
				),
			},
			{
				Config: cfg("tf-acc-tg-renamed-" + s),
				Check:  resource.TestCheckResourceAttr("zabbix_template_group.g", "name", "tf-acc-tg-renamed-"+s),
			},
			{
				ResourceName:      "zabbix_template_group.g",
				ImportState:       true,
				ImportStateVerify: true,
			},
		},
	})
}

// SNMP interface without snmp_details: no perpetual diff; ports default by interface type.
func TestAccHost_interfaceDefaults(t *testing.T) {
	host := "tf-acc-ifdef-" + acctest.RandString(8)
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: testAccProviderConfig() + fmt.Sprintf(`
resource "zabbix_host" "h" {
  name             = %[1]q
  visible_name     = %[1]q
  host_group_names = ["Linux servers"]

  interfaces {
    type = 2
    ip   = "10.0.0.2"
  }
  interfaces {
    type = 3
    ip   = "10.0.0.3"
  }
  interfaces {
    type = 4
    ip   = "10.0.0.4"
  }
}
`, host),
				Check: func(*terraform.State) error {
					ports := map[string]bool{}
					for _, i := range testAccGetHost(t, host).Interfaces {
						ports[i.Port] = true
					}
					for _, p := range []string{"161", "623", "12345"} {
						if !ports[p] {
							return fmt.Errorf("ports in Zabbix = %v, want 161, 623 and 12345", ports)
						}
					}
					return nil
				},
			},
		},
	})
}

// Swapping the main flag of two agent interfaces while an item uses one of them.
func TestAccHost_mainSwapWithItems(t *testing.T) {
	host := "tf-acc-swap-" + acctest.RandString(8)
	cfg := func(firstMain bool) string {
		return testAccProviderConfig() + fmt.Sprintf(`
resource "zabbix_host" "h" {
  name             = %[1]q
  visible_name     = %[1]q
  host_group_names = ["Linux servers"]

  interfaces {
    type = 1
    ip   = "10.0.0.1"
    main = %[2]t
  }
  interfaces {
    type = 1
    ip   = "10.0.0.2"
    main = %[3]t
  }
}

resource "zabbix_item" "ping" {
  host_id    = zabbix_host.h.id
  name       = "Ping"
  key        = "agent.ping"
  value_type = 3
}
`, host, firstMain, !firstMain)
	}
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg(true)},
			{
				Config: cfg(false),
				Check: func(*terraform.State) error {
					for _, i := range testAccGetHost(t, host).Interfaces {
						if (i.IP == "10.0.0.2") != (i.Main == "1") {
							return fmt.Errorf("main flags not swapped: %+v", testAccGetHost(t, host).Interfaces)
						}
					}
					return nil
				},
			},
		},
	})
}

// User: removing the email removes it in Zabbix. User group: read permissions changed in the UI
// show up as a diff, and removing host_group_read_ids removes them.
func TestAccUser_emailAndGroupRights(t *testing.T) {
	s := acctest.RandString(8)
	cfg := func(email, rights string) string {
		return testAccProviderConfig() + fmt.Sprintf(`
resource "zabbix_user_group" "g" {
  name = "tf-acc-ug-%[1]s"
  %[3]s
}

resource "zabbix_user" "u" {
  username       = "tf-acc-user-%[1]s"
  name           = "Test"
  password       = "Str0ng!Passw0rd-xyz"
  user_group_ids = [zabbix_user_group.g.id]
  %[2]s
}
`, s, email, rights)
	}
	userMedias := func(st *terraform.State) int {
		var users []struct {
			Medias []any `json:"medias"`
		}
		testAccAPI(t, "user.get", map[string]any{"userids": []string{st.RootModule().Resources["zabbix_user.u"].Primary.ID}, "selectMedias": "extend"}, &users)
		return len(users[0].Medias)
	}
	groupRights := func(st *terraform.State) int {
		var groups []struct {
			Rights []any `json:"hostgroup_rights"`
		}
		testAccAPI(t, "usergroup.get", map[string]any{"usrgrpids": []string{st.RootModule().Resources["zabbix_user_group.g"].Primary.ID}, "selectHostGroupRights": "extend"}, &groups)
		return len(groups[0].Rights)
	}
	var groupID string
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg(`email = "test@example.fr"`, `host_group_read_ids = ["2"]`),
				Check: func(st *terraform.State) error {
					groupID = st.RootModule().Resources["zabbix_user_group.g"].Primary.ID
					if n := userMedias(st); n != 1 {
						return fmt.Errorf("%d medias, want 1", n)
					}
					return nil
				},
			},
			{
				// Permission changed in the UI (read -> read-write): detected and set back.
				PreConfig: func() {
					var ignored any
					testAccAPI(t, "usergroup.update", map[string]any{"usrgrpid": groupID, "hostgroup_rights": []map[string]any{{"id": "2", "permission": 3}}}, &ignored)
				},
				Config: cfg(`email = "test@example.fr"`, `host_group_read_ids = ["2"]`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction("zabbix_user_group.g", plancheck.ResourceActionUpdate)},
				},
			},
			{
				// Email and permissions removed from the configuration: removed in Zabbix.
				Config: cfg(``, ``),
				Check: func(st *terraform.State) error {
					if n := userMedias(st); n != 0 {
						return fmt.Errorf("%d medias left, want 0", n)
					}
					if n := groupRights(st); n != 0 {
						return fmt.Errorf("%d permissions left, want 0", n)
					}
					return nil
				},
			},
		},
	})
}

// Membership: when the managed hosts are gone, other hosts of the group are never taken over.
func TestAccHostGroupMembership_managedHostsGone(t *testing.T) {
	if os.Getenv("TF_ACC") == "" {
		t.Skip("acceptance test (TF_ACC not set)")
	}
	testAccPreCheck(t)
	s := acctest.RandString(8)
	a, b, group := "tf-acc-gone-a-"+s, "tf-acc-gone-b-"+s, "tf-acc-gone-"+s
	// Host A's ID is written literally in the configuration (no data source: A is deleted during
	// the test), so the hosts are created first.
	testAccCreateExternalHost(t, a, a)
	testAccCreateExternalHost(t, b, b)
	cfg := testAccProviderConfig() + fmt.Sprintf(`
resource "zabbix_host_group" "g" {
  name = %q
}

resource "zabbix_host_group_membership" "m" {
  host_group_id = zabbix_host_group.g.id
  host_ids      = [%q]
}
`, group, testAccGetHost(t, a).HostID)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg,
				Check: func(st *terraform.State) error {
					// Host B joins the group outside Terraform; host A is then deleted.
					groupID := st.RootModule().Resources["zabbix_host_group.g"].Primary.ID
					var ignored any
					testAccAPI(t, "hostgroup.massadd", map[string]any{"groups": []map[string]string{{"groupid": groupID}}, "hosts": []map[string]string{{"hostid": testAccGetHost(t, b).HostID}}}, &ignored)
					testAccAPI(t, "host.delete", []string{testAccGetHost(t, a).HostID}, &ignored)
					return nil
				},
				// Host A is gone: the plan wants to add it back.
				ExpectNonEmptyPlan: true,
			},
			{RefreshState: true, ExpectNonEmptyPlan: true},
			{
				// After two refreshes, host B was not taken over and is still in the group.
				RefreshState:       true,
				ExpectNonEmptyPlan: true,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("zabbix_host_group_membership.m", "host_ids.#", "0"),
					testAccCheckHostGroups(t, b, "Linux servers", group),
				),
			},
		},
	})
}

// The provider configuration may come from a resource created in the same apply.
func TestAccProvider_unknownConfiguration(t *testing.T) {
	s := acctest.RandString(8)
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: fmt.Sprintf(`
resource "terraform_data" "password" {
  input = %q
}

provider "zabbix" {
  url      = %q
  username = %q
  password = terraform_data.password.output
}

resource "zabbix_host_group" "g" {
  name = "tf-acc-unknown-%s"
}
`, os.Getenv("ZABBIX_PASSWORD"), os.Getenv("ZABBIX_URL"), os.Getenv("ZABBIX_USERNAME"), s),
				Check: resource.TestCheckResourceAttr("zabbix_host_group.g", "name", "tf-acc-unknown-"+s),
			},
		},
	})
}
