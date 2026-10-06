# Regenerate spec.json: curl -sO https://increase.com/openapi.json && python3 extract_spec.py openapi.json spec.json
# Builds internal/increase/spec.json from Increase's published OpenAPI spec
# (https://increase.com/openapi.json): the request schemas the fake checks
# and the example objects its responses start from.
import json, sys
s = json.load(open(sys.argv[1]))
sc = s['components']['schemas']
requests = ['create_an_account_parameters', 'create_an_account_number_parameters', 'update_an_account_number_parameters',
  'create_an_account_transfer_parameters', 'create_an_ach_transfer_parameters', 'create_a_wire_transfer_parameters',
  'create_a_real_time_payments_transfer_parameters', 'reverse_an_inbound_wire_transfer_parameters',
  'create_an_external_account_parameters', 'update_a_card_parameters', 'create_a_card_details_iframe_parameters',
  'sandbox_create_an_inbound_wire_transfer_parameters', 'sandbox_create_an_inbound_ach_transfer_parameters',
  'sandbox_create_an_inbound_real_time_payments_transfer_parameters', 'sandbox_settle_an_ach_transfer_parameters',
  'sandbox_return_an_ach_transfer_parameters', 'sandbox_complete_a_real_time_payments_transfer_parameters', 'create_an_entity_parameters', 'create_a_card_parameters', 'update_an_account_parameters']
objects = ['account', 'balance_lookup', 'account_number', 'account_transfer', 'ach_transfer', 'wire_transfer',
  'real_time_payments_transfer', 'inbound_wire_transfer', 'inbound_ach_transfer', 'inbound_real_time_payments_transfer',
  'transaction', 'pending_transaction', 'entity', 'external_account', 'card', 'card_iframe_url', 'routing_number_list', 'program']
KEEP = ('type', 'properties', 'required', 'enum', 'minLength', 'maxLength', 'pattern', 'minimum', 'maximum', 'items',
    'format', 'anyOf', '$ref', 'nullable', 'additionalProperties')
def strip(o):
    if isinstance(o, dict):
        out = {}
        for k, v in o.items():
            if k == 'properties':
                out[k] = {name: strip(sub) for name, sub in v.items()}
            elif k in KEEP:
                out[k] = strip(v)
        return out
    if isinstance(o, list):
        return [strip(v) for v in o]
    return o
def resolve(o):
    if isinstance(o, dict):
        if '$ref' in o:
            return resolve(sc[o['$ref'].split('/')[-1]])
        return {k: resolve(v) for k, v in o.items()}
    if isinstance(o, list):
        return [resolve(v) for v in o]
    return o
out = {'source': 'https://increase.com/openapi.json', 'version': s['info'].get('version'), 'requests': {}, 'examples': {}, 'sources': {}}
for n in requests:
    out['requests'][n] = strip(resolve(sc[n]))
for n in objects:
    if n in sc and 'example' in sc[n]:
        out['examples'][n] = sc[n]['example']
# Each source category's own example, for transactions, pending transactions and declines.
for parent in ['transaction', 'pending_transaction']:
    src = resolve(sc[parent]['properties']['source'])
    for cat, schema in src['properties'].items():
        if cat == 'category':
            continue
        ex = None
        for alt in schema.get('anyOf', [schema]):
            if isinstance(alt, dict) and 'example' in alt:
                ex = alt['example']
        if ex is not None:
            out['sources'].setdefault(parent, {})[cat] = ex
json.dump(out, open(sys.argv[2], 'w'), indent=1, sort_keys=True)
print(len(out['requests']), 'request schemas,', len(out['examples']), 'examples,', {k: len(v) for k, v in out['sources'].items()}, 'source examples')
