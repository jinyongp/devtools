"""Opt-in real hosts, OS trust and low-port smoke on a disposable macOS/Linux host."""
import argparse
import errno
import hashlib
import http.client
import json
import os
import plistlib
from pathlib import Path
import pty
import select
import shutil
import signal
import socket
import ssl
import subprocess
import sys
import termios
import time
import uuid

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "scripts"))
from fixture_paths import create_fixture_directory


def confirm_foreground_hosts_recovery(binary, project, env, change, approve, start_server=False, agent=False, ci=False, overlong=False):
    arguments = ["run", "web"] if start_server else ["proxy", "hosts", "recover"]
    pid, master = pty.fork()
    if pid == 0:
        # Establish the keyboard interrupt a user terminal supplies.
        attrs = termios.tcgetattr(0)
        attrs[3] |= termios.ISIG
        attrs[6][termios.VINTR] = b"\x03"
        termios.tcsetattr(0, termios.TCSANOW, attrs)
        os.chdir(project)
        child_env = dict(env, TERM="dumb", DEVTOOLS_FIXTURE_NETWORK_TERMINAL="1")
        for name in ("AI_AGENT", "CODEX_THREAD_ID", "CODEX_CI", "CLAUDECODE", "CLAUDE_CODE",
                     "CURSOR_AGENT", "GEMINI_CLI", "OPENCODE", "OPENCODE_CLIENT", "CI"):
            child_env.pop(name, None)
        if agent:
            child_env["AI_AGENT"] = "1"
        if ci:
            child_env["CI"] = "true"
        os.execve(str(binary), [str(binary), "--format=text", *arguments], child_env)

    transcript = bytearray()
    status = None
    interrupt_state = None

    def read_output(timeout):
        if not select.select([master], [], [], timeout)[0]:
            return True
        try:
            chunk = os.read(master, 4096)
        except OSError as error:
            if error.errno != errno.EIO:
                raise
            return False
        transcript.extend(chunk)
        return bool(chunk)

    def read_until(token):
        deadline = time.monotonic() + 25
        while token not in transcript:
            remaining = deadline - time.monotonic()
            assert remaining > 0 and read_output(remaining), (token, transcript)

    try:
        if agent:
            read_until(b"OS helper did not complete")
            assert b"[y/N]" not in transcript and b"Password:" not in transcript, transcript
        elif not ci:
            read_until(b"[y/N]")
            assert change.encode() in transcript, transcript
            assert b"--apply" not in transcript and b"--request-id" not in transcript, transcript
            answer = b"yes" + b" " * 150 + b"no\n" if overlong else b"y\n" if approve else b"\n"
            os.write(master, answer)
        if agent or ci:
            expected_exit = 3
        elif overlong:
            read_until(b"The terminal response is too long.")
            assert b"Updating the OS hosts file" not in transcript and b"Password:" not in transcript, transcript
            expected_exit = 2
        elif approve and start_server:
            read_until(b"PLATFORM_NETWORK_SERVER_READY")
            assert transcript.count(b"[y/N]") == 1 and b"Updating the OS hosts file" in transcript, transcript
            attrs = termios.tcgetattr(master)
            interrupt_state = (os.tcgetpgrp(master), bool(attrs[3] & termios.ISIG), attrs[6][termios.VINTR])
            os.write(master, b"\x03")
            expected_exit = 130
        elif approve:
            read_until(b"The OS hosts file was updated.")
            assert transcript.count(b"[y/N]") == 1, transcript
            expected_exit = 0
        else:
            read_until(b"Hosts recovery declined")
            expected_exit = 130
        deadline = time.monotonic() + 10
        reading = True
        while time.monotonic() < deadline:
            finished, result = os.waitpid(pid, os.WNOHANG)
            if finished:
                status = os.waitstatus_to_exitcode(result)
                break
            if reading:
                reading = read_output(.02)
            else:
                time.sleep(.02)
        assert status == expected_exit, (status, interrupt_state, transcript)
        assert not ci or b"[y/N]" not in transcript, transcript
    finally:
        if status is None:
            try:
                foreground = os.tcgetpgrp(master)
                if foreground > 0 and foreground != os.getpgrp():
                    os.killpg(foreground, signal.SIGKILL)
            except OSError:
                pass
            try:
                os.killpg(pid, signal.SIGKILL)
            except (PermissionError, ProcessLookupError):
                # The PTY parent can still reap or kill the exact CLI child.
                # A failed group signal should preserve the original failure.
                try:
                    os.kill(pid, signal.SIGKILL)
                except ProcessLookupError:
                    pass
            os.waitpid(pid, 0)
        os.close(master)


def verify_linux_in_place(binary, root, sudo_path):
    fixture=root/"bind-mounted-hosts"
    fixture.write_bytes(b"127.0.0.1 localhost\n# mount fixture\n")
    script = """
import hashlib,json,os,subprocess,sys
fixture,binary=sys.argv[1:]
subprocess.run(["mount","--bind",fixture,"/etc/hosts"],check=True)
with open(fixture,"rb") as stream: before=stream.read()
inode=os.stat(fixture).st_ino
expected=hashlib.sha256(before).hexdigest()
workers=[]
for host in ("mount-one.test","mount-two.test"):
    request=json.dumps({"expected_digest":expected,"mappings":[{"host":host,"address":"127.0.0.1"}]}).encode()
    process=subprocess.Popen([binary,"__network-helper","hosts"],stdin=subprocess.PIPE)
    process.stdin.write(request)
    process.stdin.close()
    workers.append(process)
assert sorted(process.wait(timeout=10) for process in workers)==[0,3]
with open(fixture,"rb") as stream: after=stream.read()
assert after.startswith(before) and after.count(b".test")==1 and os.stat(fixture).st_ino==inode
"""
    subprocess.run([sudo_path,"-n","unshare","--mount","--propagation","private","--",
                    sys.executable,"-c",script,str(fixture),str(binary)],
                   check=True,capture_output=True,timeout=30)

def main():
    parser=argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--binary",type=Path,required=True)
    parser.add_argument("--evidence",type=Path,required=True)
    args=parser.parse_args()
    if os.environ.get("DEVTOOLS_DISPOSABLE_HOST")!="1" or os.geteuid()==0:
        parser.error("Requires DEVTOOLS_DISPOSABLE_HOST=1 and a non-root user on a disposable host with passwordless sudo available.")
    source=args.binary.resolve()
    report={"platform":sys.platform,"binary_sha256":hashlib.sha256(source.read_bytes()).hexdigest(),"result":"fail","commands":[]}
    temporary=create_fixture_directory(prefix="devtools-system-network-")
    # Retain keys and recovery state if any OS cleanup cannot be confirmed.
    if temporary:
        # macOS's /var temporary path is an OS symlink. Select the real path
        # before passing HOME to the no-follow private storage boundary.
        root=temporary;root.chmod(0o700)
        report["recovery_root"]=str(root)
        binary=root/"bin"/"devtools";binary.parent.mkdir();shutil.copy2(source,binary)
        project=root/"project";project.mkdir()
        env=dict(os.environ,DEVTOOLS_FORMAT="json",HOME=str(root),XDG_CONFIG_HOME=str(root/"config"),XDG_DATA_HOME=str(root/"data"),XDG_CACHE_HOME=str(root/"cache"))
        env.pop("DEVTOOLS_ISOLATED_ROOT",None);env.pop("DEVTOOLS_TASK_CONTEXT",None)
        original_hosts=Path("/etc/hosts").read_bytes()
        hostname="network-"+uuid.uuid4().hex[:12]+".test"
        with socket.socket() as s:s.bind(("127.0.0.1",0));backend=s.getsockname()[1]
        (project/"server.py").write_text('''import http.server,os,signal,socketserver
class Backend(http.server.HTTPServer):
 def server_bind(self):
  socketserver.TCPServer.server_bind(self)
  self.server_name,self.server_port=self.server_address[:2]
with Backend(('127.0.0.1',int(os.environ['PORT'])),http.server.SimpleHTTPRequestHandler) as server:
 if os.environ.get('DEVTOOLS_FIXTURE_NETWORK_TERMINAL')=='1':
  foreground=os.tcgetpgrp(0) if os.isatty(0) else None
  print(f'Network server terminal: pid={os.getpid()} pgid={os.getpgrp()} foreground={foreground} sigint={signal.getsignal(signal.SIGINT)!r}',flush=True)
 print('PLATFORM_NETWORK_SERVER_READY',flush=True)
 server.serve_forever()
''')
        (project/"devtools.toml").write_text(f'''profile='platform-network'
[ports.web]
port={backend}
strict=true
[proxies.web]
host='{hostname}'
port='web'
[commands.web]
exec=['python3','server.py']
inject=false
serve=['web']
[commands.web.bind]
PORT={{port='web'}}
[commands.web.ready]
exec=['python3','-c',"import os,socket; socket.create_connection(('127.0.0.1',int(os.environ['PORT'])),timeout=1).close()"]
timeout='10s'
''')
        def api(*words,error=None,env_override=None,directory=None):
            argv=[str(binary),*words]
            execution_env=env if env_override is None else env_override
            p=subprocess.Popen(argv,cwd=directory or project,env=execution_env,stdin=subprocess.DEVNULL,stdout=subprocess.PIPE,stderr=subprocess.PIPE,text=True)
            try:
                try:
                    stdout,stderr=p.communicate(timeout=30 if sys.platform=="darwin" else 45)
                except subprocess.TimeoutExpired:
                    if sys.platform=="darwin":
                        processes=subprocess.run(["ps","-axo","pid=,ppid=,comm="],capture_output=True,text=True,timeout=5)
                        rows=[line.split(None,2) for line in processes.stdout.splitlines()]
                        owned={p.pid}
                        while True:
                            expanded=owned|{int(row[0]) for row in rows if len(row)==3 and int(row[1]) in owned}
                            if expanded==owned:break
                            owned=expanded
                        for row in rows:
                            if len(row)==3 and int(row[0]) in owned and row[2]=="/usr/bin/security":
                                sample=subprocess.run(["sudo","-n","/usr/bin/sample",row[0],"1","1"],capture_output=True,text=True,timeout=10)
                                report["security_sample"]=sample.stdout+sample.stderr
                        stdout,stderr=p.communicate(timeout=120)
                    else:
                        raise
            finally:
                if p.poll() is None:
                    p.kill();p.communicate()
            code=p.returncode;text=stderr if code else stdout
            report["commands"].append({"argv":list(words),"exit":code})
            # Preparation previews can precede the single JSON envelope.
            start=text.find('{"schema_version"')
            if start<0:raise RuntimeError("Network command did not return a JSON envelope")
            result=json.JSONDecoder().raw_decode(text[start:])[0]
            if code:report["commands"][-1]["error_code"]=result["error"]["code"]
            if error:
                assert code!=0 and result['error']['code']==error,result
                return result['error']
            assert code==0,result
            return result['data']
        def mutate(*words,**kwargs):return api(*words,"--request-id",str(uuid.uuid4()),**kwargs)
        def recover(status):
            [action]=status["next_actions"]
            assert action["state"]=="ready" and action["argv"][0]=="devtools",status
            result=api(*action["argv"][1:])
            assert result["item"]["state"]=="resolved" and result["changed"]
            assert result["item"]["step_id"]==status["item"]["step_id"]
            assert api("proxy","hosts","status")["item"]["state"]=="none"
            return result

        def free_port():
            with socket.socket() as sock:
                sock.bind(("127.0.0.1",0))
                return sock.getsockname()[1]

        def verify_https(host):
            assert "127.0.0.1" in socket.gethostbyname_ex(host)[2]
            connection=http.client.HTTPSConnection(host,443,context=ssl.create_default_context(cafile=str(ca_path)),timeout=5)
            try:
                connection.request("GET","/")
                response=connection.getresponse();response.read()
                assert response.status==200,response.status
            finally:
                connection.close()

        sibling_env=None
        peer=None
        global_backend=None
        def trust_settings():
            path=root/"trust-settings.plist"
            subprocess.run(["/usr/bin/security","trust-settings-export","-d",str(path)],capture_output=True,text=True,timeout=10,check=True)
            return plistlib.loads(path.read_bytes())["trustList"]
        def check_public():
            p=subprocess.run([str(binary),"__trust-check"],input=ca_path.read_bytes(),capture_output=True,timeout=15,check=True)
            status=json.loads(p.stdout)
            assert status["known"] and not status["trusted"],status
        try:
            mutate("proxy","setup")
            setup=api("proxy","setup","--check")["item"]
            if sys.platform=="linux":assert setup["enabled"],setup
            mutate("proxy","configure","--http-address","127.0.0.1:80","--https-address","127.0.0.1:443")
            if sys.platform=="darwin":
                mutate("proxy","start",error="permission_required")
                assert not api("proxy","status")["item"]["running"]
                mutate("proxy","configure","--http-address","0.0.0.0:80","--https-address","0.0.0.0:443")
                report["specific_low_port_permission_checked"]=True
            # An agent with a foreground terminal must still use noninteractive sudo.
            denied=root/"denied";denied.mkdir()
            sudo=denied/"sudo"
            sudo.write_text("#!/bin/sh\nprintf '%s' \"$1\" > \"$0.first-arg\"\nexit 1\n");sudo.chmod(0o700)
            previous_path=env["PATH"];env["PATH"]=str(denied)+os.pathsep+previous_path
            try:
                confirm_foreground_hosts_recovery(binary,project,env,"",approve=False,start_server=True,agent=True)
                assert sudo.with_name("sudo.first-arg").read_text()=="-n"
                assert not api("process","list","--profile","platform-network","--view","history")["items"]
            finally:env["PATH"]=previous_path
            status=api("proxy","hosts","status")
            assert status["item"]["state"]=="before",status
            assert api("run","web",error="recovery_required")["details"]["reason"]=="pending_hosts_operation"
            change=f"Add {hostname} -> 127.0.0.1"
            # CI cannot answer, so a pending change stays pending there.
            confirm_foreground_hosts_recovery(binary,project,env,"",approve=False,start_server=True,ci=True)
            assert api("proxy","hosts","status")["item"]["state"]=="before"
            confirm_foreground_hosts_recovery(binary,project,env,change,approve=False,start_server=True,overlong=True)
            assert api("proxy","hosts","status")["item"]["state"]=="before"
            confirm_foreground_hosts_recovery(binary,project,env,change,approve=False,start_server=True)
            assert api("proxy","hosts","status")["item"]["state"]=="before"
            confirm_foreground_hosts_recovery(binary,project,env,change,approve=True,start_server=True)
            assert api("proxy","hosts","status")["item"]["state"]=="none"
            report["foreground_hosts_recovery"]={"decline_left_pending":True,"single_confirmation_started_server":True}
            mutate("project","up","web")
            assert "127.0.0.1" in socket.gethostbyname_ex(hostname)[2]
            c=http.client.HTTPConnection(hostname,80,timeout=5)
            c.request("GET","/path?q=1");r=c.getresponse();r.read()
            assert r.status in (301,302,307,308) and r.getheader("Location")==f"https://{hostname}/path?q=1"
            c.close()
            ca_path=root/"public.pem"
            api("proxy","ca","export","--output",str(ca_path))
            # A public-CA client verifies transport independently of Python's OS-store integration.
            c=http.client.HTTPSConnection(hostname,443,context=ssl.create_default_context(cafile=str(ca_path)),timeout=5)
            c.request("GET","/");r=c.getresponse();r.read();assert r.status==200,r.status;c.close()

            # All three routes use the same daemon, CA and genuine OS hosts file.
            peer=root/"peer";peer.mkdir()
            peer_port,global_port=free_port(),free_port()
            while peer_port==global_port or global_port==backend:global_port=free_port()
            while peer_port in (backend,global_port):peer_port=free_port()
            peer_host="peer-"+uuid.uuid4().hex[:12]+".test"
            global_host="ops-"+uuid.uuid4().hex[:12]+".test"
            shutil.copy2(project/"server.py",peer/"server.py")
            (peer/"devtools.toml").write_text((project/"devtools.toml").read_text()
                .replace("platform-network","platform-network-peer")
                .replace(str(backend),str(peer_port))
                .replace(hostname,peer_host))
            mutate("project","up","web",directory=peer)
            global_backend=subprocess.Popen([sys.executable,str(project/"server.py")],cwd=project,env=dict(env,PORT=str(global_port)),
                stdin=subprocess.DEVNULL,stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL)
            for attempt in range(50):
                try:
                    with socket.create_connection(("127.0.0.1",global_port),timeout=1):break
                except OSError:time.sleep(.05)
            else:raise AssertionError("Global fixture backend never bound")
            mutate("proxy","add","ops",str(global_port),"--global","--host",global_host)
            mutate("proxy","up","ops","--global")
            for host in (hostname,peer_host,global_host):verify_https(host)

            sudo_path=shutil.which("sudo",path=previous_path)
            assert sudo_path
            sudo.write_text("""#!/bin/sh
if [ "$#" = 5 ] && [ "$4" = __network-helper ] && [ "$5" = hosts ]; then
    if [ "$DEVTOOLS_FIXTURE_INTERRUPTION" = before ]; then exit 1; fi
    "$DEVTOOLS_FIXTURE_REAL_SUDO" "$@" || exit $?
    exit 1
fi
exec "$DEVTOOLS_FIXTURE_REAL_SUDO" "$@"
""")
            report["hosts_recovery"]=[]
            for state,interruption,method,write in (
                ("before","before","apply_saved","performed"),
                ("after","after","finalize","not_performed"),
                ("diverged","before","rebase","performed"),
            ):
                stop_id=str(uuid.uuid4())
                fault_env=dict(env,PATH=str(denied)+os.pathsep+previous_path,
                    DEVTOOLS_FIXTURE_REAL_SUDO=sudo_path,DEVTOOLS_FIXTURE_INTERRUPTION=interruption)
                expected_error="recovery_required" if state=="after" else "permission_required"
                failure=api("proxy","down","web","--request-id",stop_id,error=expected_error,env_override=fault_env)
                assert failure["details"]["facts"]["outcomes"][0]["state"]=="disabled",failure
                comment=("# devtools native recovery fixture "+uuid.uuid4().hex+"\n").encode()
                if state=="diverged":
                    insert_comment="from pathlib import Path; import sys; p=Path('/etc/hosts'); p.write_bytes(sys.stdin.buffer.read()+p.read_bytes())"
                    subprocess.run([sudo_path,"-n",sys.executable,"-c",insert_comment],input=comment,check=True,timeout=10)
                try:
                    status=api("proxy","hosts","status")
                    assert status["item"]["state"]==state and status["item"]["origin_request_id"]==stop_id,status
                    assert status["item"]["recovery_action"]==method,status
                    assert api("diagnostics")["network"]["hosts"]["recovery"]["state"]==state
                    for host in (peer_host,global_host):verify_https(host)
                    if state=="before":
                        confirm_foreground_hosts_recovery(binary,project,env,f"Remove {hostname} -> 127.0.0.1",approve=True)
                        assert api("proxy","hosts","status")["item"]["state"]=="none"
                    else:
                        if state=="after":
                            assert "--finalize-only" in status["next_actions"][0]["argv"],status
                        result=recover(status)
                        assert result["item"]["method"]==method and result["item"]["os_write"]==write,result
                    if state=="diverged":assert comment in Path("/etc/hosts").read_bytes()
                    api("proxy","down","web","--request-id",stop_id)
                    assert hostname.encode() not in Path("/etc/hosts").read_bytes()
                    for host in (peer_host,global_host):verify_https(host)
                    report["hosts_recovery"].append({"state":state,"method":method,"os_write":write,"peer_https":True,"global_https":True})
                finally:
                    if state=="diverged":
                        remove_comment="from pathlib import Path; import sys; p=Path('/etc/hosts'); data=p.read_bytes(); marker=sys.stdin.buffer.read(); assert data.count(marker)==1; p.write_bytes(data.replace(marker,b'',1))"
                        subprocess.run([sudo_path,"-n",sys.executable,"-c",remove_comment],input=comment,check=True,timeout=10)
                mutate("proxy","up","web")
                verify_https(hostname)
            if sys.platform=="linux":
                c=http.client.HTTPSConnection(hostname,443,context=ssl.create_default_context(),timeout=5)
                try:
                    c.request("GET","/")
                    raise AssertionError("System roots trusted the fresh CA before explicit trust")
                except ssl.SSLCertVerificationError:pass
                finally:c.close()
            mutate("proxy","trust")
            assert api("proxy","ca","status")["trusted"]
            if sys.platform=="darwin":
                sibling_root=root/"sibling";sibling_root.mkdir()
                sibling_env=dict(env,HOME=str(sibling_root),XDG_CONFIG_HOME=str(sibling_root/"config"),XDG_DATA_HOME=str(sibling_root/"data"),XDG_CACHE_HOME=str(sibling_root/"cache"))
                mutate("proxy","ca","init",env_override=sibling_env)
                mutate("proxy","trust",env_override=sibling_env)
                before_trust=trust_settings()
                selected_hash=hashlib.sha1(ssl.PEM_cert_to_DER_cert(ca_path.read_text())).hexdigest().upper()
                mutate("proxy","untrust")
                check_public()
                assert api("proxy","ca","status",env_override=sibling_env)["trusted"]
                after_trust=trust_settings()
                assert {k:v for k,v in before_trust.items() if k!=selected_hash}=={k:v for k,v in after_trust.items() if k!=selected_hash}
                assert after_trust[selected_hash]["trustSettings"][0]["kSecTrustSettingsResult"]==3,after_trust[selected_hash]
                # Re-importing only the public certificate cannot restore trust.
                keychain="/Library/Keychains/System.keychain"
                subprocess.run(["sudo","-n","/usr/bin/security","add-certificates","-k",keychain,str(ca_path)],check=True,capture_output=True,timeout=10)
                check_public()
                mutate("proxy","untrust")
                mutate("proxy","trust")
                assert api("proxy","ca","status")["trusted"]
                report.update(macos_reimport_rejected=True,macos_sibling_trust_preserved=True,macos_explicit_retrust=True,macos_public_deny_retained=True)
            result=subprocess.run(["curl","--noproxy","*","--silent","--show-error","--fail","--max-time","5",f"https://{hostname}/"],env=env,capture_output=True,text=True,timeout=10)
            assert result.returncode==0,result.stderr
            if sys.platform=="linux":
                verify_linux_in_place(binary,root,sudo_path)
                report["linux_bind_mount_single_writer"]=True
                replacement=binary.with_name("replacement")
                shutil.copy2(source,replacement);os.replace(replacement,binary)
                setup=api("proxy","setup","--check")["item"]
                assert setup["recovery_required"] and setup["executable_changed"] and not setup["enabled"],setup
                mutate("proxy","setup")
                setup=api("proxy","setup","--check")["item"]
                assert setup["enabled"] and not setup["recovery_required"],setup
                report["external_replacement_capability_recovery"]=True
            report.update(hosts_automatic=True,os_trust_confirmed=True,verified_https_443=True,http_80_redirect=True,system_root_https=True,noninteractive=True,noninteractive_no_child=True)
        finally:
            try:
                if global_backend is not None:
                    global_backend.terminate();global_backend.wait(timeout=10)
                status=api("proxy","hosts","status")
                if status["next_actions"]:
                    recover(status)
                if peer is not None:
                    mutate("project","down",directory=peer)
                mutate("project","down")
                plan=api("proxy","teardown","--all","--remove-ca")["item"]
                mutate("proxy","teardown","--all","--remove-ca","--apply",plan["digest"])
                mutate("proxy","setup","--remove")
                if sibling_env is not None:
                    assert api("proxy","ca","status",env_override=sibling_env)["trusted"]
                    sibling_plan=api("proxy","teardown","--all","--remove-ca",env_override=sibling_env)["item"]
                    mutate("proxy","teardown","--all","--remove-ca","--apply",sibling_plan["digest"],env_override=sibling_env)
                    assert not api("proxy","ca","status",env_override=sibling_env)["item"]["present"]
                if sys.platform=="linux":assert not api("proxy","setup","--check")["item"]["enabled"]
                assert Path("/etc/hosts").read_bytes()==original_hosts
                assert not api("proxy","ca","status")["item"]["present"]
                report["cleanup_confirmed"]=True
            except Exception as e:
                report["cleanup_error"]=type(e).__name__
                raise
            finally:
                args.evidence.parent.mkdir(parents=True,exist_ok=True)
                args.evidence.write_text(json.dumps(report,indent=2)+"\n")
        report["result"]="pass"
        args.evidence.write_text(json.dumps(report,indent=2)+"\n")
        shutil.rmtree(root)
        print(json.dumps({k:v for k,v in report.items() if k!="commands"}))

if __name__=="__main__":main()
