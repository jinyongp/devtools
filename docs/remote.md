# 다른 컴퓨터에서 명령 실행하기

[문서 목록](README.md) · [설정 편집](configuration.md) · [변수·secret과 명령 실행](cli-contract.md)

소스는 작업하는 컴퓨터에 두고 명령만 다른 컴퓨터에서 실행한다. `dvt run`이 SSH로 연결해 지금
폴더를 그대로 보내고, 명령의 출력과 종료 코드, 바뀐 파일을 여기로 가져온다. 어떤 명령이든 같은
방식으로 실행하며 커밋하거나 푸시할 필요가 없다.

protocol 33 이상의 Linux와 macOS 빌드에서 쓸 수 있고, Windows에서는 WSL에서 쓴다. 명령을 실행할 다른
컴퓨터는 Linux, macOS, [Windows 11](#windows-컴퓨터에서-실행하기) 중 무엇이든 된다. 그쪽에는 SSH
서버만 있으면 된다. devtools는 처음 연결할 때 지금 쓰는 것과 같은 버전을 자동으로 보낸다.

## 처음 설정하기

`devtools.toml`에 컴퓨터의 이름과, 주소를 읽을 환경변수를 적는다.

```toml
[remote]
run_on = ["builder", "local"]

[remote.hosts.builder]
host_env = "BUILDER_HOST"

[commands.build]
exec = ["pnpm", "build"]
outputs = ["dist"]
```

주소는 사람마다 다르므로 각자 셸 설정에 환경변수로 둔다. `user@host`나 `~/.ssh/config`의 별칭을
쓸 수 있다. 계정, 포트, 키, 중계 서버는 SSH 설정에 둔다. 저장소의 설정이 소스와 값을 모르는
서버로 보내지 못하도록 `devtools.toml`에는 주소를 직접 적을 수 없다.

```sh
export BUILDER_HOST=me@build.example.com
devtools remote check
```

`remote check`는 연결되는지, 운영체제와 Git이 무엇인지, 연결에 걸린 시간을 보여 준다. 여기에만 있는
경로가 들어 있어 보내지 않을 환경변수의 이름도 보여 준다. devtools는 SSH의 질문에 대신 답하지 않으므로
비밀번호나 처음 보는 host key를 물으면 실패한다. `ssh HOST true`가 묻지 않고 끝나게 해 둔다.

이제 평소처럼 실행한다.

```text
$ dvt run build
Running build on builder. Sent 214 files.
...
Received dist from builder.
```

처음에는 폴더 전체를 보내고 다음부터는 바뀐 파일만 보낸다. 연결은 10분 동안 열어 두고 다시 쓴다. 왕복이
72 ms인 거리를 흉내 내 재면 아무 일도 하지 않는 명령이 새 연결에서 약 1.1초, 열어 둔 연결에서 약 0.6초에
끝났다.

`devtools.toml`에 `[remote]`가 없으면 지금까지와 똑같이 여기에서 실행한다. 이전 버전은 새 설정을 모르는
필드로 거절하므로 같은 `devtools.toml`을 쓰는 사람은 모두 업데이트해야 한다.

## 실행할 곳 정하기

| 설정 | 뜻 |
| --- | --- |
| `[remote] run_on` | 프로젝트의 모든 `run`이 시도할 곳. 앞에서부터 시도한다. 없으면 `["local"]` |
| `[commands.NAME] run_on` | 그 명령에만 쓰는 순서 |
| `run --on NAME` | 이번 실행만 정한다. 가장 먼저 적용한다 |

- `local`은 지금 이 컴퓨터다. `run_on = ["builder"]`처럼 `local`이 없으면 builder를 쓸 수 없을 때
  실행하지 않고 멈춘다.
- 환경변수가 비어 있으면 그 컴퓨터를 조용히 건너뛴다. 쓰지 않는 사람은 환경변수를 정하지 않으면 된다.
  `--on`으로 지정했는데 비어 있으면 오류다.
- 연결하지 못하면 이유를 한 줄로 알리고 다음 곳으로 넘어간다. 대답이 없으면 10초까지 기다린다.
  그 뒤 10분 동안은 기다리지 않고 바로 다음 곳에서 시작하며, 돌아왔는지는 뒤에서 확인한다. 그래서
  다시 켠 직후의 첫 실행은 다음 곳에서 돌 수 있다. 어디에서 실행하는지는 매번 한 줄로 알린다.
- 로그인 실패나 명령을 실행할 수 없는 상태처럼 연결된 뒤에 생긴 문제는 넘어가지 않고 멈춘다.
- `serve`, `bind`, `compose`를 쓰는 명령과 `process start`, `project up`은 항상 여기에서 실행한다.
  `--proxy`, `--no-proxy`, `--replace`도 여기에서만 쓸 수 있다.

## 보내는 것

명령이 보는 폴더는 여기와 같다. 수정했지만 커밋하지 않은 파일, 새 파일, 권한, 링크, 빈 폴더, 수정
시각이 그대로 가고, Git 저장소면 커밋, 브랜치, 태그, 스테이징, stash, 끝나지 않은 merge나 rebase도
간다. `devtools.toml`이 저장소의 하위 폴더에 있으면 저장소 전체를 보내고 같은 하위 폴더에서 실행한다.

보내지 않는 것은 다음과 같이 정한다.

- Git 저장소에서는 Git이 무시하는 파일이 가지 않는다. 더 빼려면 `exclude`에 적는다.
- Git 저장소가 아니면 `exclude`에 적은 것만 가지 않는다. 적지 않았으면 무엇을 빼야 하는지 알 수
  없으므로 보내기 전에 멈춘다. 전부 보내려면 `exclude = []`로 적는다.
- `exclude`의 문법은 `.gitignore`와 같고 `devtools.toml`이 있는 폴더를 기준으로 한다.
- 무시되지 않은 비밀 파일이 폴더에 있으면 그 파일도 간다. 가지 않아야 하면 `exclude`에 적는다.

```toml
[remote]
exclude = ["node_modules/", ".env", "*.log"]

[commands.package]
exec = ["./package.sh"]
inputs = ["certs/dev.pem"]
outputs = ["dist", "report.html"]
```

`inputs`는 가지 않는 파일 중에서 이 명령에 필요한 것이다. 하나라도 없으면 실행하지 않는다. 적은 파일은
그 컴퓨터의 디스크에 저장되므로 비밀 값은 파일로 보내지 말고 vault에 둔다.

의존성을 설치한 폴더처럼 보낸 적이 없는 것은 그쪽에 남아 다음 실행에서 다시 쓴다.

### 환경변수와 값

셸의 환경변수는 설정 없이 함께 간다. `PATH`, `HOME`, `USER`, `SHELL`처럼 로그인할 때 정해지는 것은
그쪽 것을 쓴다. 여기에만 있는 경로가 든 변수는 빠지고, 프로젝트 폴더의 경로는 그쪽 경로로 바뀐다.
셸에 내보낸 토큰도 가므로 보내지 않으려면 그 변수를 지우고 실행한다.

`inject = true`인 명령의 값은 여기의 vault에서 읽어 연결로 보낸다. 명령의 환경변수로만 들어가고 그
컴퓨터의 디스크나 프로세스 인자에는 남지 않는다. vault가 잠겨 있으면 연결하기 전에 멈춘다. 보낸
secret은 [출력 보호](output-protection.md) 규칙대로 가린다.

명령이 안에서 다시 `dvt run`을 불러도 여기의 vault에서 값을 받는다. 안쪽 실행은 항상 그 컴퓨터에서
돌고, devtools를 따로 설치하지 않아도 된다.

필요한 도구는 그 컴퓨터에 있어야 한다. `tools`와 `requires`의 도구 검사는 그쪽에서 한다.

## 가져오는 것

명령이 끝나면 실패했더라도 바뀐 파일과 Git의 변화를 여기에 적용한다. 만든 커밋, 태그, 브랜치,
스테이징도 온다. 무시되는 파일은 `outputs`에 적은 것만 온다.

명령이 도는 동안 여기에서 같은 파일이나 브랜치를 바꿨으면 여기 것을 그대로 두고, 그쪽 것을 따로
저장한 다음 위치를 알린다. 이때 명령이 0으로 끝났어도 종료 코드는 3이다.

```text
Error: release finished on builder with exit code 0, but not all that it changed could be applied
here. What is here was kept.
```

- 겹친 파일은 `~/.local/share/devtools/remote/kept` 아래의 표시된 위치에 있다.
- 겹친 브랜치는 `refs/devtools/NAME/heads/BRANCH`로 이 저장소에 있다. 안내된 `git log`로 비교한다.

## 연결이 끊겼을 때

명령은 그쪽에서 계속 돌고, devtools가 자동으로 다시 연결해 못 본 출력부터 이어서 보여 준다.
명령을 다시 실행하지는 않는다.

- 터미널에서는 다시 연결될 때까지 기다린다. `Ctrl+C`를 누르면 기다리기만 그만두고 명령은 계속 돈다.
- 에이전트, CI, 파이프에서는 2분 뒤 `remote_result_unknown`으로 끝난다. 명령은 아직 돌고 있을 수 있다.

```sh
# 다시 붙어서 나머지 출력, 종료 코드, 파일 받기
devtools remote attach

# 그쪽 명령을 멈추고 결과를 버리기
devtools remote stop
```

받지 않은 결과가 있을 때 같은 프로젝트를 다시 실행하면 먼저 그 결과를 받아 적용하고 종료 코드를 한
줄로 알린다. 이전 출력까지 보려면 새로 실행하기 전에 `remote attach`를 쓴다. 대상이 여러 개면
터미널에서는 목록에서 고르고, 아니면 오류에 나온 실행 ID를 붙인다.

연결된 상태의 `Ctrl+C`는 여기에서 실행할 때처럼 명령에 전달된다. 터미널을 닫아도 명령이 멈춘다.

끊긴 동안의 출력은 그 컴퓨터의 메모리에 마지막 8 MiB까지 둔다. 넘치면 버린 양을 알린다. 그 컴퓨터가
다시 시작하면 명령의 결과는 알 수 없고, 바뀐 파일만 가져온다.

## Windows 컴퓨터에서 실행하기

사용하는 방법과 설정은 같다. 그쪽 Windows에서 한 번 OpenSSH 서버를 켠다. 관리자 권한으로 연 PowerShell에서
실행한다.

```powershell
Add-WindowsCapability -Online -Name OpenSSH.Server~~~~0.0.1.0
Set-Service sshd -StartupType Automatic
Start-Service sshd
```

로그인할 공개 키는 그 사용자의 `.ssh\authorized_keys`에 넣는다. 관리자 계정이면 Windows는 대신
`C:\ProgramData\ssh\administrators_authorized_keys`를 읽는다.

- 명령은 Windows의 프로그램으로 실행된다. `exec = ["sh", "-c", "..."]`는 그쪽 `PATH`에 `sh`가 있을 때만
  된다. 로그인 셸의 설정은 읽지 않고, SSH 서버의 기본 셸이 cmd든 PowerShell이든 결과는 같다.
- 파이프나 에이전트에서 실행하면 그쪽 콘솔의 코드 페이지는 UTF-8(65001)이라 cmd와 PowerShell의 한글이
  깨지지 않는다. 한글이 든 배치 파일은 UTF-8로 저장한다. 터미널에서는 Windows의 기본 코드 페이지를 쓴다.
- 파일은 바이트 그대로 오가므로 줄바꿈이 바뀌지 않는다. Windows에 없는 실행 권한은 여기의 것이 남는다.
- `aux`나 `a:b`처럼 Windows에서 쓸 수 없는 이름, `README`와 `readme`처럼 대소문자만 다른 이름이 있으면
  실행하기 전에 알리고 멈춘다.
- 프로젝트에 심볼릭 링크가 있으면 그쪽 사용자가 관리자이거나 Windows 설정의 개발자 모드가 켜져 있어야 한다.
- Git은 커밋과 스테이징 같은 Git 상태를 주고받을 때만 필요하다.
- 경로가 260자를 넘으면 열지 못하는 프로그램이 있다. 사본은 `.local\share\devtools-remote` 아래에 있어
  여기보다 경로가 길다.
- 여러 경로를 `:`로 이은 환경변수는 `;`로 바꾸지 않고 그대로 보낸다.
- SSH 서버의 기본 셸을 Git의 `bash.exe`로 바꿨으면 연결이 끝날 때 명령도 끝나므로 시작하지 않고 알린다.
  cmd나 PowerShell로 둔다.

## 저장되는 곳

| 위치 | 내용 |
| --- | --- |
| 그쪽 `~/.local/share/devtools-remote` | 보낸 devtools, 프로젝트의 사본, 예비 공간 8 MiB. 권한은 본인만 |
| 여기 `~/.local/share/devtools/remote` | 마지막으로 맞춘 상태, 겹쳐서 따로 저장한 파일. macOS에서는 devtools의 데이터 폴더 아래 `remote` |

30일 동안 쓰지 않은 사본은 자동으로 지운다. 그쪽 폴더는 직접 지워도 된다. 다음 실행이 다시 보낸다.
단, 받지 않은 결과도 함께 사라진다. 그 컴퓨터에 설치한 devtools와 그 저장소는 읽거나 바꾸지 않는다.

명령이 그쪽 디스크를 가득 채우면 예비 공간으로 결과를 가져온다. 생긴 파일을 여기에서 지우고 다시 실행하면
그쪽에서도 지워진다. Git이 무시해 가져오지 않은 파일은 `dvt run --on builder -- rm -rf dist`처럼 지운다.

## 알아둘 점

- 입력은 `ssh`처럼 미리 읽어 보낸다. 셸 스크립트에서 `while read` 안에 `dvt run`을 쓰면 남은 줄을 가져가므로
  `</dev/null`을 붙인다.
- 그쪽에서 `dvt var get`, `dvt task`처럼 `run`이 아닌 명령을 부르면 그 컴퓨터의 저장소를 읽는다.
- `dvt process list`에는 나오지 않는다. `remote attach`와 `remote stop`이 실행 중인 것을 찾는다.
- Git 설정, 훅, 로그인 정보는 가지 않고, 명령이 바꾼 Git 설정은 돌아오지 않는다. 얕은 저장소를
  그쪽에서 `git fetch --unshallow`로 채워도 그 기록은 오지 않는다.
- Git LFS 같은 필터를 쓰면 파일의 실제 내용이 간다. 그쪽에도 그 프로그램이 있어야 `git status`가 깨끗하다.
  있어도 마지막 1초 안에 저장한 파일은 수정된 것으로 보일 수 있다.
- 그쪽에 Git이 없으면 파일만 보내고 한 줄로 알린다. 명령이 그쪽에서 만든 저장소를 여기에 둘 수 없을 때도
  파일만 가져오고 알린다.
- 대소문자만 다른 두 파일처럼 그쪽에 만들 수 없는 이름이 있으면 실행하기 전에 알리고 멈춘다. 그런
  브랜치나 태그는 여기에만 남는다.
- 같은 프로젝트의 명령 여러 개를 동시에 실행할 수 있다. 여기에서처럼 한 폴더를 함께 쓴다.
- 대답 없이 끊긴 연결은 30초 안에 알아챈다.
- systemd의 `KillUserProcesses=yes`를 쓰는 컴퓨터에서는 연결이 끊기면 명령도 끝난다. `remote check`가
  이 설정을 알린다.
