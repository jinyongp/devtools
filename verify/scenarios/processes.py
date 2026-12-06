"""Installed named services: lifetime, identity, retries, ports, values and logs."""
import concurrent.futures
import json
import os
from pathlib import Path
import shlex
import signal
import socket
import subprocess
import sys
import time
import urllib.request
import uuid

root=Path.home()/"project"
root.mkdir()
env=dict(os.environ, PATH=str(Path.home()/".local/bin")+":"+os.environ["PATH"])
def execute(*args,input=None,expected=0):
    p=subprocess.run(args,cwd=root,env=env,input=input,text=True,capture_output=True,timeout=25)
    assert p.returncode==expected,(args,p.stdout,p.stderr)
    return json.loads(p.stdout if expected==0 else p.stderr)
execute("sh",os.environ["DEVTOOLS_TEST_INSTALLER"],"install","--version","0.0.0-test.1","--source",os.environ["DEVTOOLS_TEST_RELEASES"])
def api(*args,**kwargs): return execute("devtools",*args,**kwargs)["data" if kwargs.get("expected",0)==0 else "error"]
def mutate(action,*args,**kwargs): return api("process",action,*args,**kwargs)
config='''profile="services"
[ports.web]
port=24100
range=[24100,24199]
[commands.web]
exec=["python3","server.py"]
serve=["web"]
inject=true
[commands.web.bind]
PORT={port="web"}
[commands.fail]
exec=["sh","-c","exit 7"]
[commands.log]
exec=["python3","-c","print('x'*2000000)"]
[ports.tree]
port=24200
range=[24200,24299]
[commands.tree]
exec=["python3","tree.py"]
serve=["tree"]
[commands.tree.bind]
PORT={port="tree"}
[commands.stubborn]
exec=["python3","tree.py","hold"]
serve=["tree"]
[commands.stubborn.bind]
PORT={port="tree"}
[commands.starting]
exec=["python3","tree.py","before-listen"]
serve=["tree"]
'''
(root/"devtools.toml").write_text(config)
(root/"server.py").write_text('''import http.server,os,socketserver
class Handler(http.server.BaseHTTPRequestHandler):
 def do_GET(self):
  self.send_response(200);self.end_headers();self.wfile.write(os.environ.get('MESSAGE','empty').encode())
 def log_message(self,*args):pass
socketserver.TCPServer.allow_reuse_address=True
socketserver.TCPServer(('127.0.0.1',int(os.environ['PORT'])),Handler).serve_forever()
''')
(root/"tree.py").write_text('''import os,signal,subprocess,sys,time
from pathlib import Path

release = os.environ.get("DEVTOOLS_TEST_TREE_RELEASE")
if sys.argv[1:] == ["before-listen"]:
    Path(release).with_suffix(".ready").touch()
    deadline = time.monotonic() + 30
    while time.monotonic() < deadline and not Path(release).exists():
        time.sleep(.05)
    raise SystemExit(0)

child_code = """
import os, signal, socket, time
from pathlib import Path

release = os.environ.get("DEVTOOLS_TEST_TREE_RELEASE")
signal.signal(signal.SIGTERM, signal.SIG_IGN)
with socket.socket() as listener:
    listener.bind(('127.0.0.1', int(os.environ['PORT'])))
    listener.listen()
    print('ready', flush=True)
    deadline = time.monotonic() + 60
    while time.monotonic() < deadline and not (release and Path(release).exists()):
        time.sleep(.05)
"""
child=subprocess.Popen([sys.executable,"-c",child_code],stdout=subprocess.PIPE)
assert child.stdout.readline().strip()==b'ready'
if len(sys.argv)>1:
 signal.signal(signal.SIGTERM,signal.SIG_IGN)
 if release:
  Path(release).with_suffix(".ready").touch()
 while not (release and Path(release).exists()):time.sleep(.05)
''')
api("var","set","MESSAGE","--value","first")
api("env","create","local")
first=api("process","start","web")
first_id=first["request_id"]
assert str(uuid.UUID(first_id))==first_id
id=first["item"]["id"]
assert first["item"]["state"]=="running",first
assert first["item"]["inject"] is True,first
assert api("process","start","web","--request-id",first_id)["replayed"]
with concurrent.futures.ThreadPoolExecutor(max_workers=4) as pool:
    results=list(pool.map(lambda _:mutate("start","web"),range(4)))
assert all(r["item"]["id"]==id and not r["changed"] for r in results)
conflict=mutate("start","web","--env","local",expected=3)
assert conflict["code"]=="process_conflict"
stops=[action for action in conflict["details"]["remedies"] if "stop" in action.get("argv",[])]
assert len(stops)==1 and stops[0]["argv"]==["devtools","process","stop",id],conflict
# Injection reflects the running child's selection, not an edited config file.
(root/"devtools.toml").write_text(config.replace('inject=true', 'inject=false', 1))
assert mutate("start","web",expected=3)["code"]=="process_conflict"
assert api("process","status",id)["item"]["inject"] is True
(root/"devtools.toml").write_text(config)
port=api("port","show","web")["item"]["port"]
def read(expected):
    for _ in range(60):
        try:
            if urllib.request.urlopen(f"http://127.0.0.1:{port}",timeout=.2).read().decode()==expected:return
        except OSError:pass
        time.sleep(.05)
    raise AssertionError("Server response mismatch")
read("first")
api("dashboard")
api("dashboard","stop")
read("first")
assert api("process","logs",id,expected=3)["code"]=="logs_disabled"
broken=config.replace('exec=["python3","server.py"]','exec=["/definitely-not-an-installed-review-executable"]',1)
(root/"devtools.toml").write_text(broken)
blocked=mutate("restart",id,expected=127)
assert blocked["code"]=="executable_not_found",blocked
still=api("process","status",id)["item"]
assert still["state"]=="running" and still["ended_at"] is None,still
read("first")
(root/"devtools.toml").write_text(config)
api("var","set","MESSAGE","--value","second")
second=mutate("restart",id)["item"]
assert second["previous_id"]==id and second["id"]!=id
read("second")
assert not mutate("stop",id)["changed"]
read("second")
stopped=mutate("stop",second["id"])
assert stopped["item"]["state"]=="stopped"
assert stopped["request_id"]!=first_id
assert api("process","stop",second["id"],"--request-id",stopped["request_id"])["replayed"]
with socket.socket() as s:
    s.setsockopt(socket.SOL_SOCKET,socket.SO_REUSEADDR,1)
    s.bind(("127.0.0.1",port))
def finished(id, timeout=8):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        r=api("process","status",id)["item"]
        if r["ended_at"]:return r
        time.sleep(.025)
    raise AssertionError("Process did not finish")
failed=finished(mutate("start","fail")["item"]["id"])
assert failed["exit_code"]==7 and failed["reason"]=="nonzero_exit"
logged=finished(mutate("start","log","--capture-logs")["item"]["id"])
assert len(api("process","logs",logged["id"])["content"].encode())<=1<<20
tree=finished(mutate("start","tree")["item"]["id"])
assert tree["exit_code"]==0,tree
tree_port=api("port","show","tree")["item"]["port"]
def free_tree():
    for _ in range(80):
        with socket.socket() as s:
            try:s.bind(("127.0.0.1",tree_port));return
            except OSError:time.sleep(.025)
    raise AssertionError("Descendant still holds port")
free_tree()
stubborn=mutate("start","stubborn")["item"]
time.sleep(.2)
assert mutate("stop",stubborn["id"])["item"]["exit_code"]==137

requester = Path.home() / "other project"
requester.mkdir()
requester_config = requester / "devtools.toml"
fixed_config = '''profile="other"
[ports.web]
port={PORT}
strict=true
[commands.web]
exec=["python3", "-c", "import os,socket; s=socket.socket(); s.bind(('127.0.0.1',int(os.environ['PORT']))); print('bound')"]
serve=["web"]
[commands.web.bind]
PORT={port="web"}
'''
requester_config.write_text(fixed_config.replace("{PORT}", str(port)))

def allocation_conflict(tcp_state):
    blocked = subprocess.run(["devtools", "run", "--no-proxy", "web"], cwd=requester, env=env,
                             capture_output=True, text=True, timeout=10)
    assert blocked.returncode == 3 and not blocked.stdout, blocked
    details = json.loads(blocked.stderr)["error"]["details"]
    collision = next(cause for cause in details["causes"] if cause["code"] == "port_in_use")
    assert collision["reason"] == "port_allocated_elsewhere", collision
    facts = collision["facts"]
    assert facts["allocation"]["profile"] == "services" and facts["port_observation"]["status"] == tcp_state, facts
    actions = details["remedies"]
    assert len(actions) == 1 and actions[0]["argv"][:3] == ["devtools", "config", "inspect"], actions
    assert actions[0]["state"] == "ready" and actions[0]["effect"] == "read", actions
    selected = Path(execute(*actions[0]["argv"])["data"]["config_path"])
    assert selected.resolve() == requester_config.resolve(), selected
    status = api("project", "status", "web", "--dir", str(requester))["observations"][0]
    assert status["allocation"] == facts["allocation"] and not status["control"]["stop"], status
    assert status["port_observation"]["status"] == tcp_state, status

# A foreground service is controlled from a separate installed CLI invocation.
# No terminal ownership, child PID or hand-written request UUID is needed.
foreground=subprocess.Popen(["devtools","run","web"],cwd=root,env=env,stdout=subprocess.PIPE,stderr=subprocess.PIPE,text=True)
try:
    read("second")
    current=api("process","list","--mode","foreground","--command","web")["items"]
    assert len(current)==1 and current[0]["active_count"]==1,current
    foreground_id=current[0]["execution_id"]
    status=api("process","status",foreground_id)["item"]
    assert status["mode"]=="foreground" and status["control"]["stop"] and status["cleanup"]["state"]=="not_requested",status
    allocation_conflict("in_use")
    read("second")
    conflict=subprocess.run(["devtools","run","web"],cwd=root,env=env,capture_output=True,text=True,timeout=10)
    assert conflict.returncode==3 and conflict.stdout=="",conflict
    details=json.loads(conflict.stderr)["error"]["details"]
    actions=[action for action in details["remedies"] if action.get("state")=="ready" and "stop" in action.get("argv",[])]
    assert len(actions)==1 and actions[0]["argv"]==["devtools","process","stop",foreground_id],details
    text_conflict=subprocess.run(["devtools","--format","text","run","web"],cwd=root,env=env,capture_output=True,text=True,timeout=10)
    assert text_conflict.returncode==3 and text_conflict.stdout=="" and "--request-id" not in text_conflict.stderr,text_conflict
    commands=[shlex.split(line) for line in text_conflict.stderr.splitlines() if line.startswith("  devtools ")]
    assert commands==[actions[0]["argv"]],text_conflict.stderr
    stopped=execute(*commands[0])["data"]
    assert stopped["item"]["cleanup"]["state"]=="complete" and stopped["item"]["state"]=="stopped",stopped
    output,diagnostic=foreground.communicate(timeout=10)
    assert foreground.returncode!=0 and output=="" and diagnostic=="",(foreground.returncode,output,diagnostic)
    assert api("process","stop",foreground_id)["changed"] is False
    with socket.socket() as listener:
        listener.setsockopt(socket.SOL_SOCKET,socket.SO_REUSEADDR,1)
        listener.bind(("127.0.0.1",port))
finally:
    if foreground.poll() is None:
        foreground.terminate()
        foreground.communicate(timeout=10)

fixed_port_variable = "DEVTOOLS_TEST_FIXED_PORT"
requester_config.write_text(fixed_config.replace("{PORT}", '"${' + fixed_port_variable + '}"'))
env.pop(fixed_port_variable, None)
unresolved = api("project", "status", "web", "--dir", str(requester))
observation = unresolved["observations"][0]
assert not unresolved["complete"] and observation["port"] is None, unresolved
assert observation["reason"] == "network_environment_required" and not observation["control"]["stop"], observation
env[fixed_port_variable] = str(port)
allocation_conflict("free")
status_text = subprocess.run(["devtools", "--format", "text", "project", "status", "web", "--dir", str(requester)],
                             cwd=root, env=env, capture_output=True, text=True, check=True, timeout=10).stdout
assert "Port allocated elsewhere" in status_text and "no TCP listener" in status_text and "Unrecognized:" not in status_text, status_text
with socket.socket() as probe:
    probe.bind(("127.0.0.1", 0))
    alternative = probe.getsockname()[1]
env[fixed_port_variable] = str(alternative)
moved = subprocess.run(["devtools", "run", "--no-proxy", "web"], cwd=requester, env=env,
                       capture_output=True, text=True, check=True, timeout=10)
assert moved.stdout.strip() == "bound", moved
env.pop(fixed_port_variable)
assigned = api("project", "status", "web", "--dir", str(requester))
assert assigned["complete"] and assigned["observations"][0]["port"] == alternative, assigned
assert api("port", "show", "web")["item"]["port"] == port

# The same server script and working directory are not authority to stop it.
external = subprocess.Popen(["python3", "server.py"], cwd=root,
                            env=dict(env, MESSAGE="external", PORT=str(port)))
try:
    read("external")
    blocked = api("run", "--no-proxy", "web", expected=3)
    actions = blocked["details"]["remedies"]
    assert len(actions) == 1 and actions[0]["argv"][:4] == ["devtools", "project", "status", "web"], actions
    observed = execute(*actions[0]["argv"])["data"]["observations"][0]
    assert observed["state"] == "unmanaged" and not observed["control"]["stop"], observed
    read("external")
    assert api("run", "--replace", "web", expected=3)["code"] == "port_in_use"
    read("external")
finally:
    external.terminate()
    external.wait(timeout=8)

# Replace a managed execution using only the named run, keeping the exact
# predecessor alive if any other required service prevents the replacement.
api("var", "set", "MESSAGE", "--env", "local", "--value", "predecessor")
previous = mutate("start", "web", "--env", "local")["item"]
read("predecessor")
(root / "devtools.toml").write_text(broken)
assert api("run", "--replace", "web", expected=127)["code"] == "executable_not_found"
read("predecessor")
requester_config.write_text(fixed_config.replace('profile="other"', 'profile="services"').replace("{PORT}", str(port)))
wrong_worktree = subprocess.run(["devtools", "run", "--replace", "web"], cwd=requester, env=env,
                                capture_output=True, text=True, timeout=10)
assert wrong_worktree.returncode == 3 and not wrong_worktree.stdout, wrong_worktree
read("predecessor")

other_service = config + """
[commands.side]
exec=["python3","server.py"]
serve=["tree"]
[commands.side.bind]
PORT={port="tree"}
"""
(root / "devtools.toml").write_text(other_service)
side = mutate("start", "side")["item"]
(root / "devtools.toml").write_text(other_service.replace('serve=["web"]', 'serve=["web","tree"]', 1))
blocked = api("run", "--replace", "web", expected=3)
assert blocked["code"] == "port_run_active", blocked
assert blocked["details"]["target"]["name"] == "tree", blocked
assert api("process", "status", side["id"])["item"]["state"] == "running"
read("predecessor")
mutate("stop", side["id"])

# Changing serve can leave two live instances of the same command. The
# replacement must not infer which one to stop from the new port alone.
(root / "devtools.toml").write_text(config.replace('serve=["web"]', 'serve=["tree"]', 1)
                                   .replace('PORT={port="web"}', 'PORT={port="tree"}', 1))
overlapping = subprocess.Popen(["devtools", "run", "web"], cwd=root, env=env,
                               stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
try:
    deadline = time.monotonic() + 8
    while True:
        active = api("project", "status", "web")["items"]
        current = [item for item in active if item["state"] == "running" and item["mode"] == "foreground"]
        if current:
            break
        assert overlapping.poll() is None and time.monotonic() < deadline, active
        time.sleep(.025)
    ambiguous = api("run", "--replace", "web", expected=3)
    assert ambiguous["code"] == "process_conflict", ambiguous
    expected_ids = {previous["id"], current[0]["id"]}
    inspect = ambiguous["details"]["remedies"][0]["argv"]
    inspection = execute(*inspect)["data"]
    assert {item["id"] for item in inspection["items"]} == expected_ids, inspection
    assert all(item["state"] == "running" for item in inspection["items"]), inspection
    listed = subprocess.run(["devtools", "--format", "text", "process", "list", "--command", "web"],
                            cwd=root, env=env, text=True, capture_output=True, timeout=10, check=True).stdout
    assert "Conflicting runs" in listed and all(execution_id in listed for execution_id in expected_ids), listed
    mutate("stop", current[0]["id"])
    overlapping.communicate(timeout=8)
finally:
    if overlapping.poll() is None:
        overlapping.terminate()
        overlapping.communicate(timeout=8)

(root / "devtools.toml").write_text(config)
replacement = subprocess.Popen(["devtools", "run", "--replace", "--env", "", "web"], cwd=root, env=env,
                               stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
try:
    read("second")
    current = api("project", "status", "web")["items"]
    assert len(current) == 1 and current[0]["previous_id"] == previous["id"], current
    assert current[0]["mode"] == "foreground" and current[0]["env"] == "", current
    assert api("process", "status", previous["id"])["item"]["cleanup"]["state"] == "complete"
    foreground_id = current[0]["id"]
    # A second terminal can replace a foreground controller just as it can
    # replace a managed controller, and the original run returns to its shell.
    (root / "devtools.toml").write_text(config.replace(
        'exec=["python3","server.py"]',
        'exec=["python3","-c","import sys;print(sys.argv[1]);sys.exit(17)"]', 1))
    successor = subprocess.run(["devtools", "run", "--replace", "web", "--replace"], cwd=root, env=env,
                               capture_output=True, text=True, timeout=10)
    assert (successor.returncode, successor.stdout, successor.stderr) == (17, "--replace\n", ""), successor
    assert replacement.communicate(timeout=8) == ("", "")
    history = api("process", "list", "--view", "history", "--mode", "foreground", "--command", "web")["items"]
    newest = api("process", "status", history[0]["execution_id"])["item"]
    assert newest["previous_id"] == foreground_id and newest["cleanup"]["state"] == "complete", newest
    # With no live target the same explicit flag starts a fresh execution.
    cold = subprocess.run(["devtools", "run", "--replace", "web", "fresh"], cwd=root, env=env,
                          capture_output=True, text=True, timeout=10)
    assert (cold.returncode, cold.stdout, cold.stderr) == (17, "fresh\n", ""), cold
finally:
    (root / "devtools.toml").write_text(config)
    if replacement.poll() is None:
        replacement.terminate()
        replacement.communicate(timeout=8)

previous = mutate("start", "web")["item"]
missing_loader = root / "missing-loader"
missing_loader.write_text("#!/devtools-fixture/no-such-interpreter\n")
missing_loader.chmod(0o700)
(root / "devtools.toml").write_text(config.replace('exec=["python3","server.py"]', 'exec=["./missing-loader"]', 1))
outage = api("run", "--replace", "web", expected=127)
assert outage["details"]["effects"] == "partial" and outage["details"]["facts"]["outage"], outage
inspect = outage["details"]["remedies"][0]
replacement_record = execute(*inspect["argv"])["data"]["item"]
assert replacement_record["previous_id"] == previous["id"] and replacement_record["started_at"] is None, outage
assert api("process", "status", previous["id"])["item"]["cleanup"]["state"] == "complete"
(root / "devtools.toml").write_text(config)
free_tree()

if sys.platform in ("linux", "darwin"):
    # Kill the terminal client alone. Both owned processes ignore TERM and the
    # same serving port must become reusable after the owner finishes cleanup.
    def start_crash_fixture(name, command="stubborn"):
        release = root / f"{name}.release"
        instance = subprocess.Popen(["devtools", "run", "--no-proxy", command], cwd=root,
                                    env=dict(env, DEVTOOLS_TEST_TREE_RELEASE=str(release)),
                                    stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
        return instance, release

    def fixture_execution(instance, release, command="stubborn", tcp_state="in_use"):
        deadline = time.monotonic() + 8
        while time.monotonic() < deadline and not release.with_suffix(".ready").exists():
            assert instance.poll() is None, instance.communicate(timeout=3)
            time.sleep(.025)
        assert release.with_suffix(".ready").exists(), "Service tree did not start"
        status = api("project", "status", command)["observations"][0]
        assert status["control"]["stop"] and status["port"] == tree_port, status
        assert status["claim"] == "active" and status["port_observation"]["status"] == tcp_state, status
        return status["execution_id"]

    starting, starting_release = start_crash_fixture("starting", "starting")
    try:
        starting_id = fixture_execution(starting, starting_release, "starting", "free")
        # Another process can start listening after the service acquired its claim.
        with socket.socket() as listener:
            listener.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
            listener.bind(("127.0.0.1", tree_port))
            listener.listen()
            status = api("project", "status", "starting")["observations"][0]
            assert status["execution_id"] == starting_id and status["control"]["stop"], status
            assert status["owner"]["pid"] != os.getpid(), status
            assert any(proc["pid"] == os.getpid() for proc in status["listener"]["processes"]), status
            shown = subprocess.run(["devtools", "--format", "text", "project", "status", "starting"],
                                   cwd=root, env=env, capture_output=True, text=True, check=True, timeout=10).stdout
            assert "TCP listener" in shown and "Execution owner" in shown, shown
            assert f"PID {os.getpid()}" in shown and f"PID {status['owner']['pid']}" in shown, shown
        starting.kill()
        starting.wait(timeout=5)
        result = finished(starting_id)
        assert result["cleanup"]["state"] == "complete", result
        assert starting.communicate(timeout=5) == ("", "")
    finally:
        starting_release.touch()
        if starting.poll() is None:
            starting.terminate()
            starting.communicate(timeout=10)

    crash, release = start_crash_fixture("crash")
    try:
        crashed_id = fixture_execution(crash, release)
        crash.kill()
        crash.wait(timeout=5)
        result = finished(crashed_id)
        assert result["cleanup"]["state"] == "complete" and result["exit_code"] == 137, result
        assert crash.communicate(timeout=5) == ("", "")
        free_tree()
        replacement, replaced_release = start_crash_fixture("replacement")
        try:
            replacement_id = fixture_execution(replacement, replaced_release)
            assert replacement_id != crashed_id
            with concurrent.futures.ThreadPoolExecutor(max_workers=2) as pool:
                assert not any(pool.map(lambda _: mutate("stop", crashed_id)["changed"], range(2)))
            assert api("process", "status", replacement_id)["item"]["state"] == "running"
            # The old execution remains stoppable after editing the command
            # even though stopping it cannot release the new port's allocation.
            old_command = 'exec=["python3","tree.py","hold"]\nserve=["tree"]'
            changed_config = config.replace(old_command, old_command.replace('serve=["tree"]', 'serve=["alternate"]'))
            changed_config += f"\n[ports.alternate]\nport={alternative}\nstrict=true\n"
            (root / "devtools.toml").write_text(changed_config)
            try:
                changed = api("project", "status", "stubborn")
                assert changed["observations"][0]["reason"] == "port_allocated_elsewhere", changed
                stop = next(action for action in changed["next_actions"] if action["argv"][1:3] == ["process", "stop"])
                assert stop["argv"][-1] == replacement_id and "tracked execution" in stop["message"], stop
                result = execute(*stop["argv"])["data"]
                after_stop = api("project", "status", "stubborn")
                assert after_stop["observations"][0]["reason"] == "port_allocated_elsewhere", after_stop
                assert not any(action["argv"][1:3] == ["process", "stop"] for action in after_stop["next_actions"]), after_stop
            finally:
                (root / "devtools.toml").write_text(config)
            assert result["item"]["cleanup"]["state"] == "complete", result
            assert mutate("stop", replacement_id, "--request-id", result["request_id"])["replayed"]
            assert replacement.communicate(timeout=5) == ("", "")
        finally:
            replaced_release.touch()
            if replacement.poll() is None:
                replacement.terminate()
                replacement.communicate(timeout=10)
    finally:
        release.touch()
        if crash.poll() is None:
            crash.terminate()
            crash.communicate(timeout=10)
    free_tree()

    # A managed controller can disappear while its app still serves TCP. Both
    # the refusal without launch evidence and recovery from the original lock
    # must work with the records written by v0.52.3.
    lost_release = root / 'lost-controller.release'
    successor_release = root / 'recovered-service.release'
    env['DEVTOOLS_TEST_TREE_RELEASE'] = str(lost_release)
    successor = None
    try:
        lost_id = mutate('start', 'stubborn', '--no-proxy', '--capture-logs')['item']['id']
        deadline = time.monotonic() + 8
        while not lost_release.with_suffix('.ready').exists():
            assert time.monotonic() < deadline, 'managed fixture did not start'
            time.sleep(.025)
        observed = api('project', 'status', 'stubborn')['observations'][0]
        assert observed['execution_id'] == lost_id and observed['control']['stop'], observed
        assert observed['owner']['kind'] == 'managed' and observed['owner']['status'] == 'verified', observed
        os.kill(observed['owner']['pid'], signal.SIGKILL)
        deadline = time.monotonic() + 8
        while True:
            status = api('process', 'status', lost_id)
            item = status['item']
            if item['state'] == 'interrupted':
                break
            assert time.monotonic() < deadline, status
            time.sleep(.025)
        assert item['ended_at'] is None and item['control']['state'] == 'lost', item
        assert item['cleanup']['state'] == 'unknown' and item['cleanup']['scope'] == 'process_group', item
        history_args = ('process', 'list', '--command', 'stubborn', '--view', 'history')
        data_root = Path(api('project', 'inspect')['paths']['data'])
        # Keep only the files the previous release would have written.
        (data_root / 'processes' / lost_id / 'recovery.json').unlink()
        claim = data_root / 'ports' / f"run-{item['instance_id']}-{b'tree'.hex()}.lock"
        saved_claim = claim.with_suffix('.fixture')
        claim.rename(saved_claim)
        try:
            before = api(*history_args)['items']
            failed_replace = api('run', '--no-proxy', '--replace', 'stubborn', expected=3)
            assert failed_replace['code'] == 'process_cleanup_unknown', failed_replace
            assert failed_replace['details']['effects'] == 'none', failed_replace
            assert failed_replace['details']['facts']['cleanup'] == item['cleanup'], failed_replace
            blocked = subprocess.run(['devtools', '--format', 'text', 'run', '--no-proxy', '--replace', 'stubborn'],
                                     cwd=root, env=env, capture_output=True, text=True, timeout=10)
            assert blocked.returncode == 3 and not blocked.stdout, blocked
            assert blocked.stderr.startswith('Error: Could not replace "stubborn".'), blocked.stderr
            assert 'Unverified (process group)' in blocked.stderr and 'Changes may have been applied' not in blocked.stderr, blocked.stderr
            command = next(shlex.split(line) for line in blocked.stderr.splitlines() if line.startswith('  devtools '))
            inspection = subprocess.run(command, cwd=requester, env=dict(env, DEVTOOLS_FORMAT='json'),
                                        capture_output=True, text=True, check=True, timeout=10)
            services = json.loads(inspection.stdout)['data']
            assert services['directory'] == str(root) and services['profile'] == 'services', services
            assert services['observations'][0]['port_observation']['status'] == 'in_use', services
            assert any(item['id'] == lost_id and item['cleanup']['state'] == 'unknown' for item in services['items']), services
            shown = subprocess.run(command, cwd=requester, env=dict(env, DEVTOOLS_FORMAT='text'),
                                   capture_output=True, text=True, check=True, timeout=10).stdout
            assert 'Unverified execution cleanup' in shown and 'TCP in use' in shown, shown
            assert shown.index('Unverified execution cleanup') < shown.index('TCP in use'), shown
            shown = subprocess.run(['devtools', '--format', 'text', 'process', 'status', lost_id],
                                   cwd=requester, env=env, capture_output=True, text=True, check=True, timeout=10).stdout
            assert shown.startswith('stubborn: Interrupted.\n') and 'Controller lost' in shown and lost_id in shown, shown
            assert 'Unverified (process group)' in shown and 'effective_input_revision' not in shown, shown
            assert api(*history_args)['items'] == before, 'replacement published a new execution'
            assert mutate('stop', lost_id, expected=3)['code'] == 'process_cleanup_unknown'
            assert api('process', 'status', lost_id)['item']['ended_at'] is not None
        finally:
            saved_claim.rename(claim)

        other_service = config.replace('exec=["python3","tree.py","hold"]\nserve=["tree"]',
                                       'exec=["python3","tree.py","hold"]\nserve=["tree","foreign"]')
        (root / 'devtools.toml').write_text(other_service + '\n[ports.foreign]\nrange=[25000,25099]\n')
        foreign_port = api('port', 'allocate', 'foreign')['item']['port']
        try:
            with socket.socket() as foreign:
                foreign.bind(('127.0.0.1', foreign_port))
                foreign.listen()
                refused = api('run', '--no-proxy', '--replace', 'stubborn', expected=3)
                assert refused['code'] == 'port_in_use' and refused['details']['target']['name'] == 'foreign', refused
                assert api('process', 'status', lost_id)['item']['state'] == 'interrupted'
                with socket.create_connection(('127.0.0.1', tree_port), timeout=1):
                    pass
                with socket.create_connection(('127.0.0.1', foreign_port), timeout=1):
                    pass
        finally:
            (root / 'devtools.toml').write_text(config)

        successor = subprocess.Popen(['devtools', 'run', '--no-proxy', '--replace', 'stubborn'], cwd=root,
                                     env=dict(env, DEVTOOLS_TEST_TREE_RELEASE=str(successor_release)),
                                     stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
        successor_id = fixture_execution(successor, successor_release)
        recovered = api('process', 'status', lost_id)['item']
        replacement = api('process', 'status', successor_id)['item']
        assert recovered['state'] == 'stopped' and recovered['exit_code'] is None, recovered
        assert recovered['cleanup']['state'] == 'complete', recovered
        assert replacement['previous_id'] == lost_id and replacement['mode'] == 'foreground', replacement
        assert not mutate('stop', lost_id)['changed']
        assert mutate('stop', successor_id)['item']['cleanup']['state'] == 'complete'
        assert successor.communicate(timeout=8) == ('', '')
    finally:
        lost_release.touch()
        successor_release.touch()
        if successor is not None and successor.poll() is None:
            successor.terminate()
            successor.communicate(timeout=10)
        env.pop('DEVTOOLS_TEST_TREE_RELEASE')
        free_tree()

    # A new controller publishes the exact app and readiness groups. The old
    # session-only check could not safely recover two simultaneous groups.
    checked = config + '''
[commands.stubborn.ready]
exec=["python3", "recovery-probe.py"]
timeout="20s"
'''
    (root / 'devtools.toml').write_text(checked)
    (root / 'recovery-probe.py').write_text('''import os, socket, time
from pathlib import Path

release = Path(os.environ['DEVTOOLS_TEST_TREE_RELEASE'])
with socket.socket() as listener:
    listener.bind(('127.0.0.1', int(os.environ['DEVTOOLS_TEST_PROBE_PORT'])))
    listener.listen()
    release.with_suffix('.probe').touch()
    deadline = time.monotonic() + 25
    while time.monotonic() < deadline and not release.exists():
        time.sleep(.05)
''')
    probe_release = root / 'lost-probe.release'
    probe_file = probe_release.with_suffix('.probe')
    if sys.platform == 'darwin':
        repository = Path(__file__).resolve().parents[2]
        diagnostic = root / 'recovery-diagnostic'
        subprocess.run(['go', 'test', '-c', '-o', diagnostic, './internal/services'],
                       cwd=repository, env=env, capture_output=True, text=True, timeout=60, check=True)
    with socket.socket() as reservation:
        reservation.bind(('127.0.0.1', 0))
        probe_port = reservation.getsockname()[1]
    env.update(DEVTOOLS_TEST_TREE_RELEASE=str(probe_release), DEVTOOLS_TEST_PROBE_PORT=str(probe_port))
    check = None
    try:
        execution_id = mutate('start', 'stubborn', '--no-proxy')['item']['id']
        check = subprocess.Popen(['devtools', 'process', 'check', execution_id], cwd=root, env=env,
                                 stdout=subprocess.PIPE, stderr=subprocess.PIPE)
        deadline = time.monotonic() + 8
        while not probe_file.exists() or not probe_release.with_suffix('.ready').exists():
            assert time.monotonic() < deadline and check.poll() is None, 'app and probe did not reach the fixture'
            time.sleep(.025)
        observed = api('project', 'status', 'stubborn')['observations'][0]
        assert observed['execution_id'] == execution_id and observed['control']['stop'], observed
        recovery_files = [data_root / 'processes' / execution_id / file
                          for file in ('recovery.json', 'readiness-recovery.json')]

        def recovery_images():
            return [json.loads(path.read_text()) if path.exists() else None for path in recovery_files]

        # A launched child can signal readiness before its parent finishes
        # publishing the durable ownership record. Exercise a controller loss
        # after both groups have been recorded.
        deadline = time.monotonic() + 8
        images = recovery_images()
        while any(not image or not image.get('scope') for image in images):
            assert time.monotonic() < deadline and check.poll() is None, images
            time.sleep(.025)
            images = recovery_images()
        app, probe = [image['scope'] for image in images]
        assert all(image['execution_id'] == execution_id for image in images), images
        assert app['session'] == probe['session'] == observed['owner']['pid'], images
        assert app['group'] != probe['group'], images

        os.kill(observed['owner']['pid'], signal.SIGKILL)
        check.communicate(timeout=8)
        deadline = time.monotonic() + 8
        lost = api('process', 'status', execution_id)['item']
        while lost['control']['state'] != 'lost':
            assert time.monotonic() < deadline, lost['control']
            time.sleep(.025)
            lost = api('process', 'status', execution_id)['item']
        try:
            result = mutate('stop', execution_id)
        except AssertionError as error:
            if sys.platform == 'darwin':
                details = subprocess.run([diagnostic, '-test.run', '^TestDiagnoseInstalledRecovery$', '-test.v'],
                                         cwd=root, env=dict(env, DEVTOOLS_TEST_RECOVERY_EXECUTION=execution_id,
                                                            DEVTOOLS_TEST_RECOVERY_DATA=str(data_root)),
                                         capture_output=True, text=True, timeout=8)
                print(details.stdout, details.stderr, flush=True)
            raise AssertionError(('published process groups', images, 'remaining records', recovery_images(),
                                  'execution control', lost['control'], 'cleanup', lost['cleanup'])) from error
        assert result['item']['cleanup']['state'] == 'complete' and result['item']['exit_code'] is None, result
        assert mutate('stop', execution_id, '--request-id', result['request_id'])['replayed']
        with socket.socket() as available:
            available.bind(('127.0.0.1', probe_port))
    finally:
        probe_release.touch()
        if check is not None and check.poll() is None:
            check.terminate()
            check.communicate(timeout=8)
        env.pop('DEVTOOLS_TEST_TREE_RELEASE')
        env.pop('DEVTOOLS_TEST_PROBE_PORT')
        (root / 'devtools.toml').write_text(config)
        free_tree()

print("Installed process lifetime, idempotency, concurrent starts, env conflict, restart, ports and bounded logs verified")
