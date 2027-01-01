"""A repository/worktree workflow combining tasks, servers, bindings and recovery."""
import json
import os
from pathlib import Path
import runpy
import subprocess
import time
import urllib.request
import uuid

# Reuse the complete workstream specification, validation and takeover fixture.
fixture=runpy.run_path(str(Path(__file__).with_name("tasks.py")))
api=fixture["api"];project=fixture["project"];worktree=fixture["worktree"];env=fixture["env"]
config='''profile="fixture"
[ports.web]
port=26100
range=[26100,26199]
[commands.web]
exec=["python3","server.py"]
inject=true
serve=["web"]
[commands.web.bind]
PORT={port="web"}
'''
server='''import http.server,os,socketserver
class Handler(http.server.BaseHTTPRequestHandler):
 def do_GET(self):
  self.send_response(200);self.end_headers();self.wfile.write(os.environ['MESSAGE'].encode())
 def log_message(self,*args):pass
socketserver.TCPServer.allow_reuse_address=True
socketserver.TCPServer(('127.0.0.1',int(os.environ['PORT'])),Handler).serve_forever()
'''
for directory in (project,worktree):
    (directory/"devtools.toml").write_text(config)
    (directory/"server.py").write_text(server)
api("instance","name","main")
api("var","set","MESSAGE","--value","first")
def start(cwd):return api("process","start","web","--request-id",str(uuid.uuid4()),cwd=cwd)["item"]
main=start(project);parallel=start(worktree)
main_port=api("port","show","web")["item"]["port"]
other_port=api("port","show","web",cwd=worktree)["item"]["port"]
assert main_port!=other_port
def read(port,message):
    for _ in range(80):
        try:
            if urllib.request.urlopen(f"http://127.0.0.1:{port}/",timeout=.2).read().decode()==message:return
        except OSError:pass
        time.sleep(.05)
    raise AssertionError("Service response mismatch")
read(main_port,"first");read(other_port,"first")
frontend=Path.home()/"frontend";frontend.mkdir()
(frontend/"devtools.toml").write_text('''profile="frontend"
[commands.check]
exec=["python3","-c","import os,urllib.request;print(urllib.request.urlopen(os.environ['BACKEND_URL']).read().decode())"]
[commands.check.bind]
BACKEND_PORT={profile="fixture",instance="main",port="web"}
BACKEND_URL={template="http://127.0.0.1:${bind.BACKEND_PORT}/"}
''')
result=subprocess.run(["devtools","run","check"],cwd=frontend,env=env,text=True,capture_output=True,timeout=10)
assert result.returncode==0 and result.stdout.strip()=="first"
identity=project/"identity";recipient=project/"recipient";backups=project/"backups"
api("backup","keygen","--identity-file",str(identity),"--recipient-file",str(recipient))
api("backup","configure","--directory",str(backups),"--recipient-file",str(recipient))
assert len(api("process","list","--profile","fixture")["items"])==2
saved=api("backup","create","--profile","fixture")["item"]
api("var","set","MESSAGE","--value","second")
restarted=api("process","restart",main["id"],"--request-id",str(uuid.uuid4()))["item"]
read(main_port,"second");read(other_port,"first")
restore=["backup","restore","--file",saved["path"],"--identity-file",str(identity),"--profile","fixture","--as","recovered"]
preview=api(*restore)
apply=[*restore,"--apply",preview["digest"],"--request-id",str(uuid.uuid4())]
api(*apply)
assert api(*apply)["replayed"]
assert api("var","get","MESSAGE","--profile","recovered")["value"]=="first"
assert api("task","workstream","show",fixture["w"],"--profile","recovered")["item"]["state"]=="done"
api("process","stop",parallel["id"],"--request-id",str(uuid.uuid4()))
subprocess.run(["git","worktree","remove","--force",str(worktree)],cwd=project,env=env,check=True)
plan=api("cleanup","preview","--profile","fixture")
item=next(i for i in plan["items"] if i["kind"]=="missing_instance")
cleanup=["cleanup","apply",plan["id"],"--item",item["id"],"--request-id",str(uuid.uuid4())]
api(*cleanup)
assert api(*cleanup)["replayed"]
api("cleanup","restore",item["id"])
api("process","stop",restarted["id"],"--request-id",str(uuid.uuid4()))
print("Integrated repository/worktree workflow verified: task recovery, services, cross-profile URL, backup/restore and cleanup")
