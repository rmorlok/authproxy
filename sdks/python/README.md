# AuthProxy Python Tools SDK

`authproxy-tools` provides asynchronous and synchronous REST clients for
discovering and invoking permitted AuthProxy Tools. See the
[Python SDK guide](https://docs.authproxy.net/sdks/python/) for application usage.

Develop from this directory using Python 3.11 or newer.

```bash
python -m venv .venv
source .venv/bin/activate
python -m pip install -e .
python -m unittest discover -s tests -v
```

To build the package distributions, install `build` and run `python -m build`.
