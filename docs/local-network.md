# 로컬 네트워크와 공유

[문서 목록](README.md) · [설치와 첫 실행](../README.ko.md)

devtools는 서버 실행, 포트, 로컬 도메인, HTTPS와 공유를 함께 관리한다.
macOS·Linux와 Windows 네이티브에서 실행하며 WSL은 Linux 환경으로 동작한다.
Windows의 지원/검증 범위는 [Windows 안내](windows.md), 별도 client trust는 [WSL 안내](wsl.md)를 따른다.
사용자 계정의 daemon 하나가 여러 named listener를 관리한다.
새 변경의 요청 UUID는 CLI가 생성해 반환한다. 응답을 잃었으면 원래 ID와 같은 입력으로
`--request-id ID`를 지정해 재시도한다. 전체 응답 유실에 대비하려면 명시적 UUID를 미리 보존한다.

## 프로젝트 설정과 일상 실행

아래 예시는 루트의 frontend와 `api` 하위 프로젝트에 각각 `pnpm dev`가 준비되어 있고,
두 서버가 환경변수 `PORT`를 읽는 프로젝트를 기준으로 한다. 실행 도구와 서버는 devtools가 설치하지 않는다.
처음에는 `.localhost`와 기본 고포트 listener를 사용해 OS hosts·인증서 신뢰 변경 없이 확인한다.
custom host와 OS 신뢰 등록은 아래의 별도 설정 절차를 따른다.
WSL에서 Windows 브라우저로 접속할 때는 별도의 DNS·신뢰 경계를 확인한다.

```toml
profile = "shop"
env_files = [".env.local", ".env"]

[ports.web]
range = [30000, 30999]
[ports.api]
port = "${API_PORT:-31000}"
strict = true

[proxies.web]
host = "${instance.alias}.${profile}.localhost"
port = "web"
[proxies.api]
host = "api.${instance.alias}.${profile}.localhost"
port = "api"

[commands.web]
exec = ["pnpm", "dev"]
inject = false
serve = ["web"]
[commands.web.bind]
PORT = { port = "web" }
API_URL = { port = "api", format = "url" }
PUBLIC_API_URL = { proxy = "api" }

[commands.api]
exec = ["pnpm", "--dir", "api", "dev"]
inject = false
serve = ["api"]
[commands.api.bind]
PORT = { port = "api" }
```

```sh
devtools instance name main
devtools project up web api
devtools command env web
devtools proxy env api
devtools project status
```

protocol 12부터 `run`, `process start`, `project up`은 선택 명령의 `serve`와
`proxies.NAME.port`가 같은 route를 자동 준비한다. `serve`만 있고 route 선언이 없으면
일반 포트 실행이다. 별도 `proxy = true` 설정은 필요하지 않으며 지원하지 않는다.
선택한 서버의 포트를 함께 할당하고 binding·DNS·listener를 준비한 뒤
모든 서버를 시작하고 readiness를 기다린다. web이 아직 시작하지 않은 api를 참조해도
같은 batch의 포트를 사용한다. 선택하지 않은 서버는 자동으로 실행하지 않는다.
재시작은 실행 기록의 proxy 모드를 유지한다. 준비 실패 시 기존 서버를 보존하며,
일부 시작 실패 시 성공한 다른 서버는 유지한다.
foreground는 `devtools run web`, 단일 managed 서버는
`devtools process start web`를 사용한다.
`run`의 devtools 옵션은 command 이름 앞에 둔다. 이름 뒤 옵션은 child 인자다.
다른 worktree는 `instance name feature`처럼 별도 alias를 지정한다.
프로젝트 lifecycle은 현재 실제 프로젝트 디렉터리의 서버만 선택한다.
설정·값을 바꿨으면 `devtools project restart web api`로 교체한다.
`devtools project down`는 backend를 종료한다. route 비활성화는 `proxy down NAME`다.

`proxy down`으로 비활성화한 route는 자동 시작에서 그대로 둔다. `--proxy`는 matching
route가 하나 이상 있어야 하며 비활성 route도 다시 준비한다. batch에는 route 없는 DB나
worker를 함께 선택할 수 있다. 여러 route가 같은 served port를 참조하면 모두 대상이다.
누락된 network env·alias·DNS 권한이나 listener 준비 오류는 실행을 중단한다.

`devtools run --no-proxy web`, `process start web --no-proxy`,
`project up web api --no-proxy`는 준비를 생략한다. `--proxy=false`도 같다.
직접 포트로만 실행하거나 DNS를 별도로 관리할 때 사용한다. 기존 route·listener·hosts·공유를
끄지는 않는다. port·binding·값·실행 파일 검사는 계속하며 proxy URL을 직접 URL로 바꾸지 않는다.
`--no-proxy=false`는 기본 자동 모드이며, 두 flag를 함께 지정하면 값과 무관하게 오류다.
직접 `run -- PROGRAM`은 자동 준비하지 않고 `--proxy`도 허용하지 않는다.

기존 managed 실행은 옵션을 생략해도 기록된 모드를 유지한다. off 실행을 자동 모드로
전환하려면 stop 뒤 새 start/up 요청을 사용한다. restart와 값 변경 자동 restart도 기존
모드를 상속하며 network-on 실행은 disabled 상태를 존중한다. 구 UUID는 과거 계약으로
재현한다. 새 요청은 준비 모드와 대상을 고정하므로 모드 변경에는 새 UUID가 필요하다.
조회·doctor와 Dashboard 시작은 네트워크를 자동 준비하지 않는다. Dashboard의 proxy 실행
재시작은 CLI에서 수행한다.

## listener와 HTTPS

listener는 HTTP/HTTPS 주소 묶음의 이름이다. 프로젝트 `listener` 생략은 이름이
`default`인 묶음을 선택한다. `listener = "default"`를 쓸 필요는 없다.
초기 HTTP 주소는 loopback `:20200`이다. 프로젝트 또는 global route가 등록되지 않은
listener를 선택하면 `run`·`process start`·`project up`·`proxy up`이 그 listener를
loopback `20201`-`20299` 중 비어 있는 첫 포트에 HTTP로 만들고, 터미널에 만든 주소를
한 줄로 알린다. 주소를 직접 정하려면 먼저 `proxy configure --listener preview`로
등록한다. HTTPS는 명시적으로 설정한다.

앞 예시의 서버와 route를 실행한 상태에서 기본 listener에 HTTPS를 추가하는 예다.
먼저 listener를 중지한 뒤 설정하고 다시 시작한다. listener 설정만으로 backend를
재시작하지는 않으므로, 이어서 프로젝트 서버를 restart해 새 URL binding을 적용한다.

```sh
devtools proxy stop --listener default
devtools proxy configure --http-address 127.0.0.1:18080 --https-address 127.0.0.1:18443
devtools proxy configure --listener preview --http-address 127.0.0.1:18081 --https-address 127.0.0.1:18444
devtools proxy start --listener default
devtools project restart web api
devtools proxy status --all
devtools proxy ca export --output ./devtools-ca.pem
curl --noproxy '*' --cacert ./devtools-ca.pem --resolve main.shop.localhost:18443:127.0.0.1 https://main.shop.localhost:18443/
devtools proxy start --listener preview
```

proxy가 502를 반환했다면 `devtools proxy errors --listener default`로 원인과 다음 행동을 확인한다.
조회 결과의 범위와 "진단 불가"의 의미는 [HTTP proxy 전달 계약](proxy-design.md#기록한-실패-조회)을 따른다.

각 변경 명령의 `UUID`는 서로 다른 새 값으로 바꾼다.
CA 출력 파일이 이미 있으면 다른 `--output` 경로를 사용한다.
configure는 선택 listener가 중지된 상태에서 실행한다. 프로젝트 route에서
`listener = "preview"`로 묶음을 선택한다. HTTPS 시작 시 사용자 전용 CA를 생성한다.
OS 신뢰 등록은 명시 `devtools proxy trust`로 수행한다.
신뢰 등록 전에도 public CA를 지정한 client는 HTTPS를 사용할 수 있다.
HTTP는 선택 HTTPS 주소로 경로와 query를 유지해 redirect한다.
HTTPS는 활성 route의 SNI hostname만 허용한다.

Linux/WSL에서 80/443이 필요하면 최초에 `devtools proxy setup`를 실행하고
listener 주소를 `127.0.0.1:80`, `127.0.0.1:443`으로 설정한다.
Linux setup은 설치 실행 파일에 최소 bind capability를 적용한다.
실행 중인 daemon은 시작할 때의 권한을 유지한다. setup 전에 시작된 daemon이 있고
낮은 포트 listener가 설정돼 있으면, 다음 proxy·project 준비가 업그레이드와 같은 방식으로
daemon을 교체하고 실행 중이던 listener를 복원한다. 이 준비를 하지 않는 dashboard는
`devtools proxy start --listener NAME`을 안내한다.
macOS에서 권한 없이 80/443을 사용하려면 `--http-address 0.0.0.0:80
--https-address 0.0.0.0:443`을 명시한다. wildcard socket에서도 공유하지 않은 route는
loopback 요청만 허용한다. 낮은 포트의 `127.0.0.1` 등 특정 주소 bind는 권한이 필요하며
자동으로 wildcard로 바꾸지 않는다. loopback socket이 필요하면 고포트를 사용한다.
`proxy setup --check`는 상태만 읽으며 macOS setup은 bind 권한을 추가하지 않는다.
setup 의도와 실제 bind 권한은 별도로 검사한다. standalone 업데이트는 설정 의도를
보존하며 외부 package 교체로 capability가 사라지면 diagnostics가 복구를 안내한다.

## 이름 해석과 환경 변수

`dns` 생략은 `auto`다. `.localhost`는 기존처럼 hosts 파일을 수정하지 않는다.
예를 들어 `host = "api.${instance.alias}.${DEV_DOMAIN:-shop.test}"`처럼 custom host를
선언할 수 있다. custom host는 `proxy up` 또는 자동/명시 준비 시작 안에서 devtools 소유 hosts mapping을
준비한다. 별도 hosts 명령은 일상 실행에 필요하지 않다.
wildcard listener의 로컬 hosts mapping은 IPv4의 `127.0.0.1`, IPv6의 `::1`을 사용하며
`0.0.0.0`이나 `::`를 hosts에 기록하지 않는다.
변경이 필요하면 initiating CLI가 내용을 보여 주고 필요한 OS 인증을 요청한다.
승인 화면에는 hosts 파일에 실제로 추가하거나 삭제할 관리 매핑이 나온다.
Unix 비대화형 hosts 실행은 사전 승인된 sudo 권한으로 `sudo -n`을 사용한다.
에이전트가 터미널을 열어 실행해도 hosts 권한 확인은 비대화형으로 처리한다.
Windows hosts는 같은 SID의 UAC helper를 사용하며 비대화형이면 이미 승격된 token이 필요하다.
Windows trust/untrust는 대화형 터미널과 OS 인증서 확인이 필요하다. 권한 부족은
암호 입력 없이 `permission_required`다. daemon과 조회 명령은 OS를 수정하지 않는다.
`dns = "external"`은 사용자가 준비한 DNS, `dns = "hosts"`는 명시 hosts 준비다.
외부 mapping과 충돌하면 덮어쓰지 않는다. 공유 mapping은 마지막 소유 참조 해제 시 제거한다.
새 `proxy up`의 `item.prepared: true`는 선택 라우트, 로컬 DNS 매핑, 실행 중인
리스너의 준비를 확인했다는 뜻이다. HTTPS는 서버 TLS 준비까지 확인한다. backend 응답과
클라이언트 CA 신뢰는 `proxy env`와 `diagnostics`에서 따로 확인한다. 같은 요청 UUID의
재생은 과거 결과를 반환한다.

### 미완료 hosts 변경 복구

터미널에서 `dvt run <명령>`을 다시 실행하면 해당 명령이 요청하는 라우트, 리스너,
매핑과 일치하는 미완료 변경을 보여 준다. 한 번 승인하면 필요한 OS 인증을 거쳐
복구하고 서버 시작을 이어간다. 이미 파일에 반영된 변경은 복구 기록만 확정한다.
승인하지 않으면 보류 상태로 남는다.

다른 작업의 hosts 변경을 처리하려면 터미널에서 `dvt proxy hosts recover`를 실행한다.
보류된 변경을 보여 준 뒤 확인을 받고, 보류 작업이 없으면 그 상태를 알려 준다.
쓰기 없이 기록만 마무리하려면 `--finalize-only`를 붙인다.

상태만 보거나 대화형 확인을 쓸 수 없으면 다음 명령을 쓴다.

```sh
devtools proxy hosts status
```

중단된 작업이 있으면 현재 파일이 변경 전인지, 변경 후인지, 외부 편집으로 달라졌는지
표시한다. 원래 대상이나 프로젝트가 삭제된 뒤에도 데이터 저장소에서 조회할 수 있다.
미완료 매핑에 영향을 받는 라우트는 `proxy list`, `proxy env`, Dashboard에서 원인을
확인할 수 있다. 공용 파일에 소유권과 매핑이 확인되는 다른 라우트는 계속 서비스한다.

자동화에서는 `devtools --format json proxy hosts status`가 제공하는 `next_actions.argv`를 같은
데이터 저장소에서 실행한다. 이 명령에는 확인 토큰과 복구 요청 UUID가 들어간다.
외부 편집이 있으면 상태 명령이 표시한 관리 매핑의 추가와
삭제를 검토한다. 적용 전에는 저장된 변경을 실행하고, 적용 후에는 장부만 확정한다.
이전 매핑만 입증되는 외부 편집은 승인을 갱신해 보존할 수 있다. 안전한 다음 쓰기를
판정할 수 없는 경우에는 명령이 필요한 비교를 안내한다.

복구 UUID는 원래 요청 UUID와 별개다. 복구 명령이 출력한 동일 UUID는 그 복구의 재시도에
쓴다. hosts 단계가 확정되면 원래 명령의 나머지 단계는 원래 요청 UUID로 재개한다.
격리 저장소는 공유 OS 변경을 거부한다. 이미 적용된 파일의 장부 확정은 가능하다.
`proxy hosts preview/apply/remove`는 평상시 특정 라우트의 소유 매핑을 관리하는 명령이다.
일반 preview 토큰도 실제 파일과 선택 대상에 바인딩된다. `remove`는 선언한 listener가 없어도
기록된 매핑을 지운다. 선언에서 지운 라우트는 `proxy prune`으로 정리한다.

이전 CLI로 돌아가기 전에 현재 CLI에서 `proxy hosts status`가 `none`인지 확인한다.
미완료 레코드의 새 필드는 구버전의 엄격한 reader가 거부할 수 있다.

`env_files`는 프로젝트 루트 기준이다. process 환경 > 앞쪽 파일 > 뒤쪽 파일 순서다.
없는 파일은 무시하고 읽기 실패나 잘못된 dotenv는 파일·행 오류로 보고한다.
host와 string port에서 `${NAME}`은 필수, `${NAME:-fallback}`은 unset/empty 기본값이다.
한 번만 치환하며 shell을 실행하지 않는다. `${profile}`, `${instance.alias}`, `${proxy}`도 유지한다.
환경 기반 route는 activation 때 값을 고정한다. 파일 변경 시 다시 up하고 shell 환경 변경은
다음 activation에 반영한다. literal route는 DNS가 준비됐으면 다음 요청부터 변경을 반영한다.
명시 down은 TOML에서 삭제했다가 다시 추가해도 유지되며 up으로 해제한다.

port binding 기본은 숫자이고 `format = "url"`은 loopback HTTP URL이다.
proxy binding 기본은 route URL이며 HTTPS를 우선하고 표준 80/443은 생략한다.
`profile`, `instance`로 다른 등록 위치를 참조한다. `template`는 typed 필드와 함께 쓰지 않는다.
`command env`와 `proxy env`는 public network binding만 읽고 missing 입력은 `pending`으로 보고한다.
known URL, listener 실행 여부, upstream readiness, client trust는 별도 상태다.
일반 profile 변수·secret·parent 환경은 조회 결과에 포함하지 않는다.

## 실행 중인 backend와 프로젝트 없는 실행

41000에서 이미 실행 중인 서버를 연결하는 예다. devtools는 그 서버를 소유하거나 종료하지 않는다.

```sh
devtools proxy add docs 41000 --global --host docs.localhost
devtools proxy up docs --global
devtools proxy env docs --global
devtools proxy list --global
```

add는 고정 backend 포트를 참조하는 비활성 전역 route를 만든다.
이미 실행 중인 backend에는 up으로 연결하며 process를 인수하거나 종료하지 않는다.
서버도 devtools로 시작하려면 기존 외부 서버를 사용하지 않는 별도 흐름으로 실행한다.
다음 `server.py`는 주입된 `PORT`를 읽는 서버 파일로 미리 준비해야 한다.

```sh
devtools proxy run docs --global -- python3 server.py
```

연결을 정리할 때는 `proxy down docs --global`,
전역 선언까지 제거할 때는 `proxy rm docs --global`를 사용한다.
foreground run은 포트가 비었을 때
정확한 포트를 claim하고 `PORT`, `URL`, `ROUTE_URL`과 모든 global peer의
`DEVTOOLS_<NAME>_PORT/URL/ROUTE_URL`을 주입한다. 정규화된 이름 충돌은 거절한다.
child 종료 코드·stdio·signal을 전달하고 종료 시 claim을 해제한다.
project/global 동명이름은 별도 scope다. global 선택에는 `--global`을 쓴다.

## 다른 장치에 공유하기

개발 도구가 공개 Origin과 backend Host를 비교한다면 해당 route에
`host_policy = "preserve"`를 설정한다. 생략은 기존 `rewrite` 동작이다.
전역 route는 `proxy add ... --global --host-policy preserve`로 생성한다.
공유도 이 정책을 상속한다. TCP 연결은 계속 loopback 할당 포트를 사용한다.
Framework별 allowlist와 기존 전역 route 전환·복구는 [호환성 가이드](proxy-compatibility.md)를 따른다.

```sh
devtools expose start web --provider lan --alias shop.local --auth-file /private/path/basic-auth
devtools expose start web --provider cloudflared --auth-file /private/path/basic-auth
devtools expose start web --provider tailscale --serve-port 8443 --no-auth
devtools expose list
devtools expose status EXPOSURE_ID
devtools expose stop EXPOSURE_ID
```

auth 파일은 사용자 전용 regular file에 `user:password`를 담는다. `--auth-stdin`도 지원한다.
공유에는 인증 입력 또는 명시 `--no-auth`가 필요하다. 비밀은 argv·설정·공개 상태에 저장하지
않고 daemon 메모리에서만 보유한다. daemon 종료 뒤 인증 복원은 `auth_required`로 닫힌 상태가 된다.
stop 후 새 UUID로 다시 시작한다. 공유 중 route/listener/port/alias 변경은 pin으로 보호한다.
source 변경이나 provider 실패는 대상 ingress와 열린 stream만 종료하고 복구 상태로 남긴다.
`expose list`에는 진행 중인 공유와 아직 정리할 리소스가 남은 공유가 표시된다. 공개하기 전에
실패한 시작은 route pin과 포트 예약까지 정리하므로 현재 목록과 이력에 남지 않는다. 원인은 시작
명령의 오류로 확인한다. provider나 프록시의 결과를 확인하지 못한 시작만 `recovery_required`로
남으며 `expose stop`으로 정리한다. URL이 생성되기 전에 실패한 공유의 URL 열은 `—`로 표시된다.
Cloudflared·Tailscale 공유의 loopback 포트는 시작할 때 빈 포트로 정한다. 그 사이 다른 프로그램이
포트를 차지하면 다른 빈 포트로 옮겨 시작한다.

LAN은 외부에서 도달 가능한 명시 listener 주소가 필요하다. 중지 상태에서
`--http-address 0.0.0.0:18080 --https-address 0.0.0.0:18443`처럼 설정한다.
`.local` alias를 자동으로 mDNS 광고하지 않는다. client DNS·방화벽·public CA 신뢰를 준비한다.
Cloudflared와 Tailscale은 설치된 executable만 사용하며 자동 설치·로그인은 하지 않는다.
Tailscale은 로그인과 tailnet HTTPS가 필요하고 선택 Serve 포트의 소유 handler만 정리한다.
설정은 LocalAPI ETag를 조건으로 갱신한다. 다른 사용자가 동시에 변경하면 덮어쓰거나 삭제하지
않고 `tailscale_configuration_changed`로 복구를 요구한다. LocalAPI 접근 권한과 조건부 갱신
지원이 필요하며 해당 자격증명은 메모리에서만 사용한다.
다른 포트·경로는 유지한다. Cloudflare Quick Tunnel은 provider 제약으로 SSE를 지원하지 않는다.
Cloudflared·Tailscale 공유는 고정 route의 loopback bridge에서 인증과 확정 public authority를 검사한다.
외부 HTTPS 요청을 내부 HTTP bridge에서 다시 리디렉션하지 않으며 backend에는 확정 public scheme/host를 전달한다.
공유 Basic 인증에 사용한 `Authorization`은 backend에 전달하지 않는다. `--no-auth`에서는
애플리케이션 인증을 위해 해당 헤더를 그대로 전달한다. backend 연결 풀은 공유별로 재사용하며,
공유 중지나 source 변경 시 해당 공유의 요청·stream과 idle 연결을 정리한다.
HTTPS로 설정한 LAN 공유의 HTTP 요청은 인증을 요구하기 전에 확정 HTTPS URL로 리디렉션한다.
경로와 query는 보존한다. HTTP만 설정한 LAN 공유는 HTTP를 사용한다. Cloudflared·Tailscale의
loopback bridge는 provider가 앞단에서 TLS를 종료하므로 이 LAN 리디렉션 대상이 아니다.

## 격리, WSL과 정리

`devtools --isolated-root /tmp/demo proxy ...` 또는 `DEVTOOLS_ISOLATED_ROOT`는 config/data/cache/runtime을
분리하고 daemon과 child에도 전달한다. `.localhost`와 고포트 HTTPS는 사용할 수 있다.
공유 hosts·OS trust·설치 실행 파일 capability 수정은 차단한다. kernel TCP 포트와 provider는
계속 공유된다. WSL Linux hosts·CA 신뢰는 Windows browser DNS·신뢰와 별개다.

```sh
devtools diagnostics
devtools proxy teardown --listener preview
devtools proxy teardown --listener preview --apply DIGEST
devtools proxy teardown --all --remove-ca
devtools proxy teardown --all --remove-ca --apply DIGEST
```

teardown은 preview와 같은 선택·digest로 apply한다. 선택 exposure·origin·listener·hosts 참조를
정리하고 route를 비활성화하며 프로젝트 TOML과 global 선언은 보존한다. 대상 라우트는 지금 그
listener가 서비스하는 라우트와, 선언이 사라져 활성 기록만 남은 라우트다. 미리보기에서 라우트별
상태를 확인한다.

선언에서 지운 라우트가 남긴 hosts 줄과 활성 기록은 listener를 유지한 채 다음 명령으로 정리한다.

```sh
devtools proxy prune
devtools proxy prune --apply DIGEST --request-id UUID
```

미리보기가 출력한 적용 명령을 그대로 실행한다. 위치가 없거나 설정을 읽을 수 없는 기록은
지우지 않고 이름을 지정하는 명령을 안내한다. checkout을 옮겼다면 먼저 `instance move`를 쓴다.
`proxy hosts status`, `diagnostics`, `doctor`는 남은 고아가 있을 때 같은 명령을 안내한다.
기본 정리는 공유 CA와 신뢰를 유지한다. 명시 `--all --remove-ca`만 남는 TLS 참조를 다시 확인하고
OS untrust 확인 뒤 private key를 제거한다. 실패·불확실한 신뢰 상태는 키와 복구 기록을 보존한다.
macOS untrust는 해당 CA의 불신 기록을 남기고 키체인의 인증서를 삭제한다. 공개 인증서만
다시 등록해도 신뢰되지 않으며, 명시적인 `proxy trust`로 다시 신뢰할 수 있다.
inactive 선언만으로 CA를 영구 유지하지 않는다. isolated root의 공유 OS untrust는 차단한다.
backup/profile transfer는 CA·인증 key·exposure session·host mapping·실행 상태를 옮기지 않는다.

dashboard의 Processes 화면은 listener·route URL·TLS·공유 상태와 선택 listener start/stop,
exposure stop을 제공한다. hosts 준비와 proxy 모드 restart는 initiating CLI를 안내한다.
전체 계약은 [network design](network-design.md)을 참고한다.
provider 문서: [Cloudflare Quick Tunnels](https://developers.cloudflare.com/tunnel/get-started/quick-tunnels/),
[Tailscale Serve](https://tailscale.com/docs/reference/tailscale-cli/serve).
