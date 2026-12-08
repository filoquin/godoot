# godoot

Experimento: usar el ORM de Odoo 20 desde Go para lecturas masivas, sin pasar por los workers de Odoo.

- `go_orm/`: el módulo. La raíz del repo es un directorio de addons. Exporta el esquema (modelos, tablas, `_inherits`, campos con tipo, store, relación, tabla m2m, translate, company_dependent, related, depends) una vez por cambio de registry: una generación en `go_orm_schema` y una fila por modelo en `go_orm_schema_model`. Lo hace el proceso que actualizó módulos, o el primer worker que no encuentra generación para el sequence actual, con un advisory lock; el resto hace un SELECT. Se escribe modelo por modelo, así que la memoria es la de un modelo.
- `go_orm/go/orm/`: ORM de solo lectura, en Go, dentro del módulo.
  - `domain.go`: traduce dominios a SQL. `env.go`: `env.Model(m).Search / SearchRead / Browse().Read`.
  - `schema.go`: carga perezosa, Go lee de la base solo los modelos que usa.
  - `access.go`: permisos de `ir.access` como `BaseModel._access_domain('read')`: OR de los permisos de los grupos del usuario (implícitos incluidos), AND las restricciones globales y el acceso de los padres `_inherits`. `any` aplica el acceso del comodelo y `any!` no. El dominio de acceso se evalúa como superusuario y sin filtro de activos. Sin `uid` (o con `uid` 1), Go no aplica permisos.
  - `pyexpr.go`: evaluador de expresiones Python para los dominios de `ir.access` (la idea de `web/static/src/core/py_js`). Contexto: `user` (registro, se lee con el ORM Go), `company_ids`, `company_id`, `time.strftime`. Lo que no conoce es error: falla cerrado.
  - Resolver: lo que Go no puede traducir (campos no almacenados con método de búsqueda, `compute_sql`, reglas con expresiones o campos que no conoce, modelos que sobreescriben `_search`) se le pide al addon por `POST /go_orm/resolve`. Odoo devuelve el dominio optimizado (`optimize_full`, solo campos almacenados) y el SQL de su `_search`. Go usa el dominio si puede y, si no, `id IN (<sql de Odoo>)`.
- `go_orm/controllers/main.py`: el endpoint del resolver. Token en el parámetro `go_orm.token`.
- `go_orm/go/cmd/go-orm/`: servicio HTTP (`POST /search_read`, `GET /health`). Cambia de generación de esquema cuando el addon exporta una nueva, y vacía la caché de permisos cuando cambian `orm_signaling_stable` o `orm_signaling_groups`. Con `GO_ORM_ODOO_URL` y `GO_ORM_ODOO_TOKEN` usa el resolver.

El código Go va dentro del módulo, pero no en `static/`: Odoo sirve esa carpeta públicamente por HTTP.

## Cómo se prueba

El harness está en `/opt/proyectos/godoot/godoot` y usa el contenedor `odoo-20` (Go instalado ahí) y la base `godoot`.

```
./godoot test    # unit tests, sin base
./godoot cases   # Odoo genera el oráculo: ids de cada dominio de go_orm/go/orm/testdata/gen_cases.py
./godoot odoo    # Odoo HTTP en :8079 (resolver), sin crons para que los datos no cambien
./godoot it      # compara los ids de Go con los de Odoo: solo Go y Go + resolver
./godoot serve   # servicio en :8090
```

El oráculo es la respuesta (ids), no el SQL: el SQL de Odoo queda en el fixture solo para depurar.

## Benchmark: Libro IVA Ventas

`go_orm_bench_ar/` es un módulo aparte para medir dónde Go hace diferencia: procesamiento que en Odoo es Python, no SQL.

- `populate/ar_invoices.xml`: blueprint de `populate` con facturas argentinas preimpresas (sin factura electrónica): 1.000 clientes RI y CF con CUIT válido, facturas y notas de crédito A y B, IVA 21% y 10,5%. Base 5.000 facturas; `--scale 20` da unas 100.000. Las facturas que quedan sin líneas se borran antes de validar.
- `populate/__init__.py`: generador `ar.cuit`. `odoo-bin populate` no importa las carpetas `populate/`, por eso el módulo lo importa desde su `__init__`.
- `go/vatbook/`: los TXT de ARCA del Libro IVA Ventas (`Ventas.txt`, `IVA_Ventas.txt`), portados de `l10n_ar_reports`. Odoo pasa cada factura por el motor de impuestos; Go toma las bases y los impuestos de los apuntes guardados, con el mismo redondeo de la compañía (`round_globally` redondea la base del grupo una sola vez). Solo ventas; un partner del exterior da `ErrUnsupported`.

```
odoo-bin db init godoot_ar --country ar --language es_AR
odoo-bin -d godoot_ar -i l10n_ar_reports,populate,go_orm,go_orm_bench_ar
odoo-bin -d godoot_ar -u populate     # para que populate encuentre el blueprint
odoo-bin populate -d godoot_ar -b go_orm_bench_ar.ar_invoices --seed 42 -j 4 [--scale 20]
GODOOT_DB=godoot_ar ./godoot vatbook  # Odoo y Go, con tiempos, y compara byte a byte
```

| Facturas | Odoo | Go | Archivos |
|---:|---:|---:|---|
| 4.749 | 28,8 s | 0,7 s | idénticos |

## Notas de Odoo 20

- La señal de recarga es `orm_signaling_registry` (tabla), ya no la secuencia `base_registry_signaling`.
- `ir.model.access` ya no existe: los permisos van en `ir.access` (`operation` + `domain`), que también absorbe lo que antes eran `ir.rule`.
- `_order` puede ser una property: hay que leerlo desde una instancia del modelo.
- `ir.config_parameter.get_param` ya no existe: hay getters con tipo (`get_str`, `get_int`, ...).
- `env.companies` sin `allowed_company_ids` en el contexto son todas las compañías del usuario.
- `_search` aplica el acceso así: si el dominio de acceso es FALSE, `check_access` decide entre error (sin permiso sobre el modelo) y resultado vacío.
- Paths con punto: `a.b op v` es `a any [(b op v)]`. Para many2one el submodelo se busca con `active_test=False`; para x2many, con el filtro de activos.

## Límites conocidos

- Después de un `-u`, el esquema se exporta dos veces: el proceso que actualiza todavía ve el sequence viejo (Odoo avisa del cambio después de los hooks), y el primer worker que recarga lo vuelve a exportar con el nuevo.
- En un deploy escalonado con código distinto entre nodos, gana la generación del primero que escribe.

- Sin resolver: campos no almacenados con método de búsqueda, `compute_sql` y los modelos que sobreescriben `_search` (`ir.attachment`, `mail.message`, `product.product`, ...) devuelven `ErrUnsupported`. Excepción en `TrustedSearchOverrides`: `account.move.line`.
- El override de `_search` solo se respeta en el modelo de la búsqueda, no en los comodelos de un `any`.
- `Browse().Read` no chequea permisos: lee los ids que le pasan.
- Si una regla de acceso da FALSE para un comodelo dentro de un `any`, Go deja el subquery vacío; Odoo podría dar error.
- Many2one en lectura devuelve `[id, rec_name]`, no el `display_name` de Odoo. Si el `rec_name` del comodelo es heredado (`res.users`), el nombre sale `false`.
- El orden por un many2one usa el id, no el `_order` del comodelo. Los x2many se leen ordenados por id y sin filtrar inactivos.
- Fallback de idioma: `lang` y después `en_US` (Odoo encadena más idiomas).
- Sin `unaccent`.
