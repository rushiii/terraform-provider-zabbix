---
page_title: "zabbix_item Resource"
subcategory: ""
description: |-
  Manages a Zabbix item (élément de collecte). Supports SNMP items (type 2).
---

# zabbix_item (Resource)

Creates, reads, updates, and deletes a Zabbix item. Typically used on a template (host_id = template id).

## Example Usage

```terraform
resource "zabbix_item" "lamp_hours" {
  host_id    = zabbix_template.videoprojecteur.id
  name       = "Temps de la lampe"
  key        = "epson.lamp.hours"
  snmp_oid   = ".1.3.6.1.4.1.1248.4.1.1.1.1.0"
  units      = "!h"
  delay      = "10m"
  history    = "90d"
  trends     = "365d"
  delay_flex = "50s/1-5,09:00-18:00"
  enabled    = true
}
```

## Schema

### Required

- `host_id` (String) ID of the host or template to attach the item to.
- `name` (String) Item name.
- `key` (String) Item key (e.g. epson.lamp.hours).
- `snmp_oid` (String) SNMP OID (e.g. .1.3.6.1.4.1.1248.4.1.1.1.1.0).

### Optional

- `type` (Number) Item type: 0=Zabbix agent, 1=SNMPv1, 2=SNMPv2c, 3=SNMPv3. Default: 2.
- `value_type` (Number) Value type: 0=float, 1=string, 2=log, 3=unsigned, 4=text. Default: 3.
- `units` (String) Display units (e.g. !h for hours). Removing it clears the units in Zabbix.
- `delay` (String) Update interval (e.g. 10m, 60s). Default: `10m`, or `0` for item types without an interval (trapper 2, SNMP trap 17, dependent 18).
- `history` (String) History storage period (e.g. 90d). Default: 90d.
- `trends` (String) Trends storage period (e.g. 365d). Default: `365d` for numeric values (`value_type` 0 and 3), `0` otherwise (Zabbix keeps no trends for character, log and text values).
- `delay_flex` (String) Flexible and/or scheduling intervals in Zabbix format, separated by `;`, e.g. `50s/1-5,09:00-18:00` or `50s/1-5,09:00-18:00;md1-5`. They are added to `delay` (sent as `10m;50s/1-5,09:00-18:00`). The older form `50s;1-7,00:00-24:00` is still accepted.
- `enabled` (Bool) Whether the item is enabled. Default: true.

### Read-only

- `id` (String) Item ID.

## Interfaces

Items of type Zabbix agent (0), IPMI (12), JMX (16), SNMP trap (17) and SNMP (20) on a host use the
host's main interface of the matching type, which must exist. Items on templates need none.

## Import

```bash
tofu import zabbix_item.lamp_hours 12345
```
