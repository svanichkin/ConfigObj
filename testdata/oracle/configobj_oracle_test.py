import json
import sys

import configobj
from configobj import ConfigObj


def dump_section(sec):
    out = {
        "name": sec.name,
        "depth": sec.depth,
        "scalars": list(sec.scalars),
        "sections": list(sec.sections),
        "comments": {k: list(v) for k, v in sec.comments.items()},
        "inline_comments": dict(sec.inline_comments),
        "initial_comment": list(getattr(sec, "initial_comment", [])),
        "final_comment": list(getattr(sec, "final_comment", [])),
        "values": {},
    }
    for k in sec.scalars:
        v = sec[k]
        out["values"][k] = v
    for k in sec.sections:
        out["values"][k] = dump_section(sec[k])
    return out


def main():
    text = sys.stdin.read()
    cfg_text = text
    spec_text = None
    unrepr_flag = False
    if cfg_text.startswith("#!unrepr\n"):
        unrepr_flag = True
        cfg_text = cfg_text[len("#!unrepr\n") :]
    if "\n---CONFIGSPEC---\n" in text:
        cfg_text, spec_text = text.split("\n---CONFIGSPEC---\n", 1)
    payload = {"oracle_version": getattr(configobj, "__version__", None)}
    try:
        if spec_text is None:
            c = ConfigObj(cfg_text.splitlines(), unrepr=unrepr_flag)
        else:
            c = ConfigObj(cfg_text.splitlines(), configspec=spec_text.splitlines(), unrepr=unrepr_flag)
        payload.update(
            {
                "ok": True,
                "indent_type": c.indent_type,
                "initial_comment": list(c.initial_comment),
                "final_comment": list(c.final_comment),
                "tree": dump_section(c),
                "write": c.write(),
            }
        )
        if spec_text is not None:
            v = c.validate(configobj.SimpleVal())
            payload["validate"] = v
            payload["flatten_errors"] = configobj.flatten_errors(c, v)
            payload["extra_values"] = configobj.get_extra_values(c)
    except Exception as e:
        payload.update(
            {
                "ok": False,
                "error": {
                    "type": type(e).__name__,
                    "message": str(e),
                    "line_number": getattr(e, "line_number", None),
                    "line": getattr(e, "line", None),
                },
            }
        )
    sys.stdout.write(json.dumps(payload, ensure_ascii=False, sort_keys=True))


if __name__ == "__main__":
    main()
