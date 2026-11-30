import csv
import importlib.util
import re
import sys
from pathlib import Path

root = Path(__file__).resolve().parents[3]
spec = importlib.util.spec_from_file_location("points", root / "scripts/generate_native_points.py")
points = importlib.util.module_from_spec(spec)
spec.loader.exec_module(points)
load = points.load_json

def public_matrix(path):
    with path.open(newline="") as stream:
        for row in csv.DictReader(stream):
            yield {
                "family": {"VRC700 family": points.C700, "VRC720 family": points.C720}[row["family"]],
                **{key: int(row[key], 16) for key in ("opcode", "group", "register")},
                "name": row["name"],
                "reply_widths": [int(n) for n in row["candidate_reply_value_bytes"].split(" or ")] if row["candidate_value_type"] else [],
                "value_type": row["candidate_value_type"],
                "unit": row["candidate_unit"],
                "enumeration": row["candidate_enumeration"],
            }

matrix = list(public_matrix(Path(sys.argv[1])))
matrix_names = {}
for row in matrix:
    identity = (row["opcode"], row["group"], row["register"])
    if matrix_names.setdefault(identity, row["name"]) != row["name"]:
        raise points.InputError(f"controller matrix has conflicting names for {identity}")


def load_rows(path, kind):
    if kind == "register_matrix":
        return matrix
    rows = load(path, kind)
    if kind == "controller_names":
        for row in rows:
            key = row["key"]
            identity = (key["operation"], key["group"], key["register"])
            if identity in matrix_names:
                row["canonical_name"] = matrix_names[identity]
    return rows


points.load_json = load_rows
grouped, services = {}, {}
points.controller_locations(root, grouped, services)
points.register_service_locations(root, grouped, services)
buckets = {}
for point in points.assemble(grouped, services):
    places = point["locations"]
    for place in places:
        family = point["device_class"]
        group, register, opcode = (place[k] for k in ("group", "register", "opcode"))
        if family != "controller" and not ((opcode, len(place["selector"].split())) in ((0x0d, 2), (0x54, 5))):
            continue
        if family == "controller" and opcode not in (2, 6):
            continue
        width_candidate = place["codec"] == points.U8_OR_U16
        if width_candidate:
            place["codec"] = points.U16
        narrowed = dict(point, locations=[place], families=[], codec="", declaration="", unit="", enumeration=[])
        point_text = points.point_literal(narrowed).strip().rstrip(",")
        point_text = point_text.replace("[]Location", "[]nativepoints.Location").replace("[]EnumerationLabel", "[]nativepoints.EnumerationLabel")
        bucket = f"b524_{opcode:02x}_{group:02x}" if family == "controller" else "b509_" + family
        buckets.setdefault(bucket, []).append(f"{{point: nativepoints.Point{point_text}" + (", oneByteCandidate: true" if width_candidate else "") + "},")

named = {(row["key"]["operation"], row["key"]["group"], row["key"]["register"])
         for row in load(root, "controller_names")}
rules = points.instance_rules(root)
opcode, group = 0, 0
for line in Path(sys.argv[2]).read_text().splitlines():
    if line.startswith("## OP="):
        opcode = int(line.split()[1].split("=")[1], 16)
    elif line.startswith("## "):
        opcode = 0
    elif opcode in (2, 6) and (heading := re.match(r"### GG=(0x[0-9A-F]+)", line)):
        group = int(heading[1], 16)
    elif opcode in (2, 6) and (row := re.match(r"\| (0x[0-9A-F]{4})(?:-(0x[0-9A-F]{4}))? \| (\([^|]+\)) \|", line)):
        start = int(row[1], 16)
        end = int(row[2], 16) if row[2] else start
        count = re.search(r"([0-9]+) regs", row[3])
        if count and int(count[1]) != end - start + 1:
            continue
        rule = "indexed" if opcode == 6 else rules.get((group, opcode), ("unknown",))[0]
        for register in range(start, end + 1):
            if (opcode, group, register) in named:
                continue
            named.add((opcode, group, register))
            bucket = f"b524_{opcode:02x}_{group:02x}"
            location = f'Opcode: {opcode:#04x}, Group: {group:#04x}, Register: {register:#06x}, InstanceRule: "{rule}"'
            buckets[bucket].append('{point: nativepoints.Point{DeviceClass: "controller", Primary: 0xb5, '
                                   'Secondary: 0x24, Locations: []nativepoints.Location{{' + location + '}}}},')

b509_names = {
    "b509_boiler": "b509Boiler",
    "b509_heat_pump": "b509HeatPump",
    "b509_heat_pump_interface_unit": "b509HeatPumpInterfaceUnit",
}
for name, rows in sorted(buckets.items()):
    go_name = b509_names.get(name, name)
    (root / f"driver/rows/native/{name}_rows.go").write_text(
        'package native\n\nimport "github.com/Project-Helianthus/helianthus-ebusreg/vaillant/nativepoints"\n\n'
        f"var {go_name}Rows = []registerRow{{\n" + "\n".join("\t" + row for row in rows) + "\n}\n"
    )
print(sum(map(len, buckets.values())), len(buckets))
