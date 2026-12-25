"""Check the Digdag guide and the reviewed conformance inputs without running Digdag."""

import hashlib
import json
from pathlib import Path
import re
import sys


ROOT = Path(__file__).resolve().parents[1]
GUIDE = 'governance/README.md'
BASELINE = 'governance/baseline.json'
CASES = 'governance/conformance/cases.json'
LINK = re.compile(r'\[([^\]\n]+)\]\(([^)\s]+)\)')


def require(condition, message):
    if not condition:
        raise ValueError(message)


def unique_pairs(pairs):
    result = {}
    for key, value in pairs:
        require(key not in result, f'duplicate JSON key: {key}')
        result[key] = value
    return result


def load(path):
    try:
        data = json.loads(path.read_text(encoding='utf-8'), object_pairs_hook=unique_pairs)
    except ValueError as error:
        raise ValueError(f'{path}: {error}') from error
    require(isinstance(data, dict), f'{path}: expected a JSON object')
    return data


def digest(value):
    data = json.dumps(value, sort_keys=True, separators=(',', ':'), allow_nan=False)
    return hashlib.sha256(data.encode()).hexdigest()


def prose(text):
    # Changing a citation's location need not change the rule it supports.
    return ' '.join(LINK.sub(r'\1', text).split())


def check_links(root, guide):
    agents = (root / 'AGENTS.md').read_text(encoding='utf-8')
    readme = (root / 'README.md').read_text(encoding='utf-8')
    for name, text in [('AGENTS.md', agents), ('README.md', readme), (GUIDE, guide)]:
        targets = {target for _, target in LINK.findall(text)}
        if name != GUIDE:
            require(GUIDE in targets, f'{name}: missing link to {GUIDE}')
        if name == 'AGENTS.md':
            for section in ('change-decisions', 'portability-boundary', 'verification', 'governance-check'):
                require(f'{GUIDE}#{section}' in targets, f'{name}: missing link to {section}')
        if name == 'README.md':
            targets = {t for t in targets if t.startswith('governance/')}
        for target in sorted(targets):
            if target.startswith(('https://', 'http://')):
                continue
            path, _, fragment = target.partition('#')
            source = root / name
            dest = (source.parent / path).resolve() if path else source
            require(dest.is_relative_to(root) and dest.exists(), f'{name}: invalid link {target}')
            if not fragment:
                continue
            content = dest.read_text(encoding='utf-8')
            if re.fullmatch(r'L\d+', fragment):
                valid = 1 <= int(fragment[1:]) <= len(content.splitlines())
            else:
                headings = re.findall(r'^#+ (.+)$', content, re.MULTILINE)
                valid = any(re.sub(r'[^\w -]', '', h.lower()).replace(' ', '-') == fragment
                            for h in headings)
            require(valid, f'{name}: unresolved anchor {target}')


def java_tests(path):
    # The guide cites JUnit 4 methods, including a class with block-commented tests.
    source = re.sub(r'/\*.*?\*/|//[^\n]*', '', path.read_text(encoding='utf-8'), flags=re.DOTALL)
    if not re.search(rf'\bclass\s+{re.escape(path.stem)}\b', source):
        return set()
    methods = set()
    for annotations, kind, name in re.findall(
            r'((?:@\w+(?:\([^)]*\))?\s+)+)public\s+(?:final\s+)?(class|void)\s+(\w+)', source):
        if '@Ignore' in annotations:
            if kind == 'class':
                return set()
        elif kind == 'void' and re.search(r'@Test\b', annotations):
            methods.add(name)
    return methods


def check_java_links(root, guide):
    tests = {}
    selectors = set()
    for label, link in LINK.findall(guide):
        path = link.partition('#')[0]
        if '/src/test/java/' not in path or not path.endswith('.java'):
            continue
        test = root / 'governance' / path
        if path not in tests:
            methods = java_tests(test)
            tests[path] = methods
            qualified = path.split('/src/test/java/')[1][:-5].replace('/', '.')
            selectors.add(qualified)
            selectors.update(qualified + '.' + m for m in methods)
        cls, _, method = label.partition('.')
        require(test.stem == cls and tests[path] and (not method or method in tests[path]),
                f'{GUIDE}: unresolved JUnit check {label} in {path}')
    return tests.keys(), selectors


def guide_pins(root, guide):
    check_links(root, guide)
    test_paths, selectors = check_java_links(root, guide)
    pins = {}
    goals = set()
    routes = []
    for goal, description, route in re.findall(r'^\| (G\d+) \| (.+?) \| (.+?) \|$', guide, re.MULTILINE):
        require(goal not in goals, f'{GUIDE}: duplicate {goal}')
        require(LINK.search(route), f'{goal}: missing verification route')
        goals.add(goal)
        for _, target in LINK.findall(route):
            contract = re.match(r'#(inv-[a-z-]+-\d{3})-', target)
            if contract:
                routes.append((goal, contract[1].upper()))
        pins['goal:' + goal] = digest(prose(description))

    sections = re.split(r'^## (.+)$', guide, flags=re.MULTILINE)
    require(len(set(sections[1::2])) == len(sections[1::2]), f'{GUIDE}: duplicate section')
    sections = dict(zip(sections[1::2], sections[2::2]))
    for title in ('Change decisions', 'Portability boundary'):
        pins['policy:' + title] = digest(prose(sections[title]))
    _, label, body = sections['Goals'].partition('**Non-goals.**')
    pins['policy:Non-goals'] = digest(prose(label + body))

    contracts = {}
    for section in re.split(r'^### ', sections['Behavior contracts'], flags=re.MULTILINE)[1:]:
        heading, _, body = section.partition('\n')
        ident = heading.split(' ', 1)[0]
        require(re.fullmatch(r'INV-[A-Z-]+-\d{3}', ident), f'{GUIDE}: invalid ID {ident}')
        require(ident not in contracts, f'{GUIDE}: duplicate {ident}')
        rule, _, check = body.partition('**Check:**')
        preserve = re.match(r'\s*\*\*Preserve \(([^)]+)\)\.\*\*', rule)
        require(preserve and '**May change:**' in rule and '**Breaks it:**' in rule and check.strip(),
                f'{ident}: expected Preserve, May change, Breaks it and Check')
        contracts[ident] = preserve[1].split(', ')
        for goal in contracts[ident]:
            require(goal in goals, f'{ident}: unknown goal {goal}')

        evidence = [label for label, link in LINK.findall(check) if link.partition('#')[0] in test_paths]
        require(evidence, f'{ident}: no linked Java check')
        pins['contract:' + ident] = digest([prose(rule), sorted(evidence)])

    for goal, ident in routes:
        require(goal in contracts.get(ident, ()), f'{goal}: unrelated contract {ident}')
    for selector in re.findall(r'--tests\s+(\S+)', sections['Verification']):
        require(selector in selectors, f'{GUIDE}: unresolved --tests {selector}')
    groups = re.findall(r'^\| `([a-z][\w-]*)` \|', sections['Verification'], re.MULTILINE)
    require(groups and len(groups) == len(set(groups)), f'{GUIDE}: missing or duplicate --case rows')
    return pins, set(contracts), set(groups)


def case_pins(specs, contracts, groups):
    require(set(specs) == groups, f'{CASES}: --case table mismatch: {sorted(set(specs) ^ groups)}')
    pins = {}
    for group, spec in specs.items():
        ids = spec['contracts']
        require(isinstance(ids, list) and ids and len(ids) == len(set(ids)),
                f'{group}: missing or duplicate contracts')
        for ident in ids:
            require(ident in contracts, f'{group}: unknown contract {ident}')
        shared = {k: v for k, v in spec.items() if k != 'cases'}
        for key in ('contracts', 'seed', 'observations'):
            if key in shared:
                require(isinstance(shared[key], list), f'{group}: invalid {key} list')
                shared[key] = sorted(shared[key])
        pins['inputs:' + group] = digest(shared)
        require(isinstance(spec['cases'], list) and spec['cases'], f'{group}: expected nonempty case list')
        names = set()
        for index, case in enumerate(spec['cases'], 1):
            name = case['name']
            require(re.fullmatch(r'[a-z][\w-]*', name), f'{group}: invalid case name {name!r}')
            require(name not in names, f'{group}: duplicate case {name}')
            names.add(name)
            # Server cases share a revision/attempt history. Local cases start independently.
            position = f'{index}/' if group in ('retry', 'reset') else ''
            if 'markers' in case:
                require(isinstance(case['markers'], list), f'{group}/{name}: invalid marker list')
                case = dict(case, markers=sorted(case['markers']))
            pins[f'case:{group}/{position}{name}'] = digest(case)
    return pins


def file_pins(root):
    # Include the driver and *both* sources of input files copied by run.py.
    sources = {
        'governance/conformance': ('run.py', 'config.dig', 'ordered.dig', 'wait.sh', 'reset.dig'),
        'digdag-tests/src/test/resources/acceptance': (
            'params.dig', 'params_visibility/params_visibility.dig', 'params_visibility/helper.py',
            'resume/resume.dig', 'retry/retry-1.dig', 'retry/retry-2.dig', 'retry/retry-3.dig'),
    }
    for folder, files in sources.items():
        for name in files:
            path = f'{folder}/{name}'
            data = (root / path).read_bytes().replace(b'\r\n', b'\n')
            yield 'file:' + path, hashlib.sha256(data).hexdigest()


def verify(root):
    pins, contracts, groups = guide_pins(root, (root / GUIDE).read_text(encoding='utf-8'))
    pins.update(case_pins(load(root / CASES), contracts, groups))
    pins.update(file_pins(root))
    baseline = load(root / BASELINE)
    differences = []
    for key in sorted(pins.keys() | baseline.keys()):
        if key not in pins:
            differences.append(f'missing {key}')
        elif baseline.get(key) != pins[key]:
            reason = 'changed' if key in baseline else 'new'
            differences.append(f'{reason} {key}: {pins[key]}')
    if differences:
        raise ValueError('REVIEW against ' + BASELINE + ':\n  ' + '\n  '.join(differences))
    count = sum(k.startswith('case:') for k in pins)
    return f'{len(contracts)} contracts, {len(groups)} groups, {count} cases (static only)'


if __name__ == '__main__':
    try:
        print('PASS:', verify(ROOT))
    except (OSError, ValueError, KeyError, TypeError) as error:
        sys.exit(f'FAIL: {error}')
