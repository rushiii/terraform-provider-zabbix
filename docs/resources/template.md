---
page_title: "zabbix_template Resource"
subcategory: ""
description: |-
  Manages a Zabbix template and its host group links.
---

# zabbix_template (Resource)

Manages a Zabbix template.

## Example Usage

```terraform
resource "zabbix_template_group" "custom" {
  name = "Templates/Custom"
}

resource "zabbix_template" "custom_icmp" {
  host = "Template Custom ICMP"
  name = "Template Custom ICMP"

  host_group_ids = [zabbix_template_group.custom.id]
}
```

## Schema

### Required

- `host` (String) Internal template name (Zabbix `host` field).
- `host_group_ids` (Set of String) IDs of the groups of the template: **template groups** on Zabbix 6.2 and later (`zabbix_template_group`, or `data.zabbix_template_group` for an existing one such as "Templates"), host groups before 6.2.

### Optional

- `id` (String) Resource ID.
- `macros` (Map of String) User macros of the template, as `macro => value` (e.g. `{ "{$SNMP_COMMUNITY}" = "public" }`). When not set, the template's macros are left unchanged; `macros = {}` removes them all.
- `name` (String) Visible template name.

## Behavior

- If `name` is omitted or empty, it defaults to the same value as `host`. A visible name set
  later in the Zabbix UI is then kept (it is not reset when the template changes).
- `host_group_ids` must be existing IDs in Zabbix. On Zabbix 6.2+, a host group ID (from
  `zabbix_host_group`) is refused with `object does not exist`: use a template group.

## Import

```bash
tofu import zabbix_template.custom_icmp 10001
```
