"""Create the three standard-library Go overlays without copying their continuations."""

import argparse
import json
from pathlib import Path
import shutil
import subprocess


# The marker includes the cursor. Keep the target file off disk; gopls opens its overlay.
CASES = (("encoding/csv", "writer.go", b"\t\treturn errInvalid"),
         ("image/color", "color.go", b"return uint32(c."),
         ("go/token", "position.go", b"func (pos *Position) IsValid() bool { return pos."))


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument('out', type=Path)
    dest = p.parse_args().out
    dest.mkdir(parents=True, exist_ok=False)
    for package, target, marker in CASES:
        info = json.loads(subprocess.check_output(['go', 'list', '-json', package]))
        root = Path(info['Dir'])
        work = dest / root.name
        work.mkdir()
        (work / 'go.mod').write_text(f'module example.org/{root.name}\n\ngo 1.22\n')
        for file in info['GoFiles']:
            if file != target:
                shutil.copyfile(root / file, work / file)
        data = (root / target).read_bytes()
        end = data.index(marker) + len(marker)
        stem = "writer" if package == "encoding/csv" else root.name
        (work / (stem + '.prefix')).write_bytes(data[:end])


if __name__ == '__main__':
    main()
