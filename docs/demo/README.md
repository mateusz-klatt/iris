# Record the Iris terminal demo

Use Iris 0.1.19 or later, Python 3, Bash, and [VHS](https://github.com/charmbracelet/vhs)
with its dependencies on `PATH`. The tape uses Menlo on macOS. Run from the Iris checkout:

~~~sh
python3 docs/demo/rehearse.py --no-pauses
vhs docs/demo/iris.tape
~~~

VHS writes `docs/demo/iris.gif`. The rehearsal starts a real `iris serve` on an
ephemeral loopback port, registers two synthetic sessions through the documented
hub API, and validates each claim, message receipt and handoff before displaying
it. It stops the child hub and discards its temporary database and bearer. No
client model runs, and the recording shows only the synthetic project.
