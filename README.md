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
- `populate/ar_invoices_hard.xml`: 600 facturas más, para correr después del anterior, con casos fuera del camino simple: percepción de IVA, IVA exento y no gravado (Go los calcula), IVA con precio incluido y percepción de importe fijo (Go los rechaza).
- `populate/__init__.py`: generador `ar.cuit`. `odoo-bin populate` no importa las carpetas `populate/`, por eso el módulo lo importa desde su `__init__`.
- `go/vatbook/`: los TXT de ARCA del Libro IVA Ventas (`Ventas.txt`, `IVA_Ventas.txt`), portados de `l10n_ar_reports`.
- `go/vatbook/testdata/odoo_vatbook.py`: Odoo exporta los mismos archivos (el oráculo). `python_vatbook.py`: el mismo método de Go escrito en Python, como control.

### Qué hace distinto

Odoo arma cada factura con `_get_rounded_base_and_tax_lines`, que vuelve a correr el motor de impuestos sobre cada línea, y lo llama dos veces por factura: una para las alícuotas (`_get_vat()` sin `base_lines`) y otra para el comprobante. En el perfil es el 78% del tiempo.

Go no corre el motor: toma el impuesto de los apuntes de impuesto guardados y calcula la base como `precio × (1 − descuento) × cantidad`, redondeada como la compañía (`round_globally` redondea la base de cada alícuota una sola vez). Eso es igual al motor solo en el caso simple. Una factura con algo de esto se rechaza (falla cerrado) o, con `-skip-unsupported`, queda afuera y se lista en `unsupported.txt`:

- impuesto que no es porcentual (fijo, división, grupo);
- precio con impuesto incluido (`price_include_override`, o la compañía si está vacío);
- impuesto que afecta la base de otros (`include_base_amount`);
- dos impuestos con el mismo código de IVA en una línea o, con `round_globally`, en la factura;
- líneas de redondeo, pronto pago, descuento global o no deducibles.

Solo ventas; un partner del exterior da `ErrUnsupported`.

```
odoo-bin db init godoot_ar --country ar --language es_AR
odoo-bin -d godoot_ar -i l10n_ar_reports,populate,go_orm,go_orm_bench_ar
odoo-bin -d godoot_ar -u populate     # para que populate encuentre el blueprint
odoo-bin populate -d godoot_ar -b go_orm_bench_ar.ar_invoices --seed 42 -j 4 [--scale 20]
odoo-bin populate -d godoot_ar -b go_orm_bench_ar.ar_invoices_hard --seed 7   # opcional
GODOOT_DB=godoot_ar ./godoot vatbook  # Go, Python y Odoo, con tiempos, y compara byte a byte
```

| Base | Facturas en el TXT | Odoo | Mismo método en Python | Go | Archivos |
|---|---:|---:|---:|---:|---|
| simple | 4.749 | 18,6 s | 0,82 s | 0,49 s | idénticos |
| con casos difíciles | 5.104 (222 rechazadas) | 20,2 s | 0,91 s | 0,53 s | idénticos |
| simple, `--scale 20` | 94.975 | 434,9 s | 14,6 s | 9,0 s | idénticos |

Casi toda la ganancia viene del método (no recalcular y leer por conjuntos), no de Go: la misma estrategia en Python baja de 435 s a 15 s con 95.000 facturas, y Go suma 1,6× sobre eso. La base de 95.000 facturas (550.000 apuntes, 1 GB) tarda 1 h 12 min en cargarse: la validación es secuencial.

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
