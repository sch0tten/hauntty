**2 of 58**: `hv1/vm-008, hv2/vm-046`

Not checked (not read, so not known to be clean): **2**: `hv1/vm-009, hv2/vm-055`

| fact | machines | of | which |
|---|---:|---:|---|
| `ctr image=registry.test/front:2.1 scope=podman/system name=front state=running facts=19` | 19 | 58 | `hv1/vm-{003,006,012,015,018,021,024,027,030} hv2/vm-{033,036,039,042,045,048,051,054,057,060}` |
| `ctr image=registry.test/queue:7 scope=podman/user:appsvc name=queue state=running ports=0.0.0.0:5672->5672/tcp facts=15` | 15 | 58 | `hv1/vm-{004,008,012,016,020,024,028} hv2/vm-{032,036,040,044,048,052,056,060}` |
| `ctr image=registry.test/cache:5 scope=docker/system name=cache state=running facts=5` | 5 | 58 | `hv1/vm-012, hv1/vm-024, hv2/vm-036, hv2/vm-048, hv2/vm-060` |
| `ctr image=registry.test/worker:1.0.3 scope=docker/system name=worker state=running facts=5` | 5 | 58 | `hv1/vm-012, hv1/vm-024, hv2/vm-036, hv2/vm-048, hv2/vm-060` |

Not checked (not read, so not known to be clean): **2**: `hv1/vm-009, hv2/vm-055`
