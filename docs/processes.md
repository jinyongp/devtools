# 개발 프로세스 관리

[문서 목록](README.md) · [설치와 첫 실행](../README.ko.md)

`devtools process`는 이름 명령의 foreground 실행과 백그라운드 관리 실행을 각 실행 ID로
같은 인터페이스에서 조회·제어한다. `process start`는 agent 세션과 별도로 supervisor가 관리하는
새 실행을 시작한다. 프로젝트 명령의 요구 사항 검사, var/sec/env 주입과 port binding은
`devtools command run`과 같다.
Windows에서는 상위 host Job이 종료되면 함께 종료될 수 있다. 실제 PC의 터미널 닫기 동작은
미검증이며 [Windows 안내](windows.md#storage-and-processes)의 수명 경계를 따른다.

## 공통 실행 계약 — protocol 24

이름 명령을 `devtools run NAME`으로 실행하면 기존 process 저장소에 `mode: foreground`로
등록한다. stdin/stdout/stderr와 자식 종료 코드는 그대로 유지한다. 다른 터미널이나
에이전트에서 `process list`로 실행 ID를 찾고 `process status/stop/check/wait`를 사용할 수 있다.
worker 재시작이나 hot reload는 같은 실행 ID를 유지한다. 명시적인 `process restart`는
최신 설정으로 새 managed 실행을 만들며 이전 실행 ID에 대한 stop은 새 실행에 영향을 주지 않는다.

```sh
devtools process list --mode foreground
devtools process list --mode managed --state running
devtools process list --state stopping
devtools schema process status
devtools schema process stop
```

현재 서비스와 실행 이력의 페이지·범위·필터는 [탐색 계약](cli-navigation.md)을 따른다.
모드 필터는 실행 선택에 적용한 뒤 서비스별로 요약한다. 자식 PID마다 실행 행을 만들지 않는다.
서비스를 선언하지 않은 foreground 일회성 명령은 실행 중에만 현재 목록에 나타난다.
정상 종료 뒤 기록은 history에서 조회한다. 관리 실행과 해결이 필요한 실패/불명 상태는
기존 현재 서비스 규칙을 유지한다.
TTY의 foreground/background와 devtools의 foreground/managed 모드는 별개다.

macOS와 Linux에서는 `serve`를 선언한 `run NAME`을 같은 Devtools 바이너리의 별도 프로세스가
관리한다. 터미널 CLI가 비정상 종료되면 실행 관리 프로세스가 앱 그룹을 정리하고 서비스의 실행
잠금을 해제한다. 터미널 작업이 `Ctrl+Z`로 일시 정지된 동안에도 다른 터미널에서 실행 ID로
`process stop`을 요청할 수 있다. 셸에 일시 정지된 작업이 남아 있으면 `fg`로 종료 결과를 받는다.

### 현재 터미널에서 교체하기

```sh
dvt run --replace dev:web
```

`--replace`는 `serve`를 선언한 명령에 사용한다. 같은 저장소와 프로젝트 인스턴스에서 해당 명령의
실행 하나를 Devtools가 제어할 수 있으면, 이번 호출의 설정과 값을 준비한 뒤 이전 실행을 정리한다.
새 실행은 현재 터미널에 연결되며 실행 기록의 `previous_id`로 이전 실행을 확인할 수 있다.
활성 후보가 하나면 제어기가 끊긴 과거 기록이 남아 있어도 그 후보의 제어권과 서비스 점유를
확인해 교체한다. 활성 후보 없이 중단 기록이 하나면 해당 실행의 복구 가능성을 확인한다.
macOS와 Linux에서 소유 그룹을 확인할 수 있으면 `--replace`가 그룹을 정리하고 같은 호출에서
새 실행을 시작한다. 정리 여부가 불명확하거나 실행 후보가 여러 개면 실행 ID와 확인 방법을
표시한다. 다른 실행이 필요한 서비스를 점유하고 있으면 교체 전에 충돌을 표시한다.

환경, 값 번들, 프록시 설정과 자식 인자는 이번 `run` 호출을 따른다. 설정이나 hosts 준비 단계에서
실패하면 이전 실행은 계속 동작한다. 이전 실행을 정리한 뒤 시작에 실패하면 그 상태와 새 실행을
확인할 명령을 표시한다. 교체 뒤에는 현재 터미널에서 `Ctrl+C`로 종료할 수 있다.

Protocol 25의 서비스 충돌 안내는 인증된 제어 연결이 확인되면 실제 실행 ID를 넣은
`process stop` 명령 하나를 제공한다. 저장된 ID나 PID만으로 중지 가능하다고 판단하지 않는다.
중지 대상을 확인하지 못하면 같은 profile과 디렉터리의 `project status NAME`을 안내한다.
이 명령은 서비스 claim을 가진 실행과 TCP 리스너의 PID 및 프로그램 이름을 각각 보여준다.
중지 대상은 인증된 실행 ID로 확인한다. 관측한 프로세스의 실행 인자나 환경변수는 읽지 않는다.
고정 포트를 다른 프로젝트에 할당했거나 전역 설정에서 예약했다면 할당 주체와 TCP 점유 상태를
따로 표시한다. 다른 프로젝트의 영구 할당이 충돌 원인이면 현재 프로젝트의 포트 설정을 확인해
다른 포트를 선택한다. 실행을 중지한 뒤에도 영구 할당은 남는다.
global backend는 해당 global route의 `proxy env`로 포트를 확인한다.

`project status`는 기본 10초 안에 조회하며 `--timeout`으로 조정한다. 실행 기록의 저장소 전환이
필요해도 포트 관측 결과를 반환하고 `complete: false`, `diagnostics`, `next_actions`로
미완료 영역과 `doctor --storage --fix` 안내를 함께 제공한다. 끝난 실행은 제외하되 소유 범위
정리 여부가 불명확한 기록은 보존한다. 기존 할당이 없으면 호출자의 환경과 설정된 env 파일을
사용해 고정 포트를 해석한다. 암호화된 프로필 값과 포트 할당은 그대로 유지한다.

실행 응답에는 다음 공통 필드가 있다. CLI JSON과 저장된 요청 조회는
같은 실행 정의를 사용한다. text는 표시 형식이며 자동화는 JSON과 command schema를 사용한다.

| 필드 | 의미 |
| --- | --- |
| `mode` | `foreground` 또는 `managed`. |
| `state` | 앱 수명. `stopping`은 소유 프로세스 정리 진행 중이다. |
| `control.state` | `available`, `unavailable`, `lost`, `ended`. |
| `control.stop/restart/check` | 관측한 상태에서 제공할 수 있는 작업. 실제 요청의 권한·설정·동시성 검사는 별도로 적용한다. |
| `control.reason` | 제어 가능 여부의 근거. 저장된 capability만으로 live 제어를 추정하지 않는다. |
| `cleanup.scope` | Unix `process_group`, Windows `windows_job`, 과거 기록의 `unknown`. |
| `cleanup.state` | `not_requested`, `pending`, `complete`, `unknown`. |
| `cleanup.reason` | 정리 관측의 근거. `complete`는 선언한 소유 범위에만 적용한다. |
| `ready_configured/readiness` | 기존 준비 검사. 수명·제어·정리 상태와 별개다. |

종료 요청 수락과 정리 완료는 구분한다. stop은 소유 프로세스·readiness probe 종료와
서비스 claim 해제 뒤 terminal 기록 및 lease 해제를 확인한다. 아직 진행 중이면
`process_pending`, 제어기 손실 등으로 정리를 확인할 수 없으면
`process_cleanup_unknown`과 `effects: unknown`을 반환한다. 후자는 상태와 포트 점유를 먼저 조회한다.
복구에 필요한 증거가 부족하면 과거 terminal 기록의 stop도 `cleanup: unknown`을 보존한다.
저장된 요청의 replay는 원래 결과다. 현재 상태는 execution ID로 따로 조회한다.

Unix에서는 그룹 리더를 정리 완료까지 reap하지 않아 PID/그룹 식별자의 재사용을 막는다.
부모가 먼저 종료해도 같은 그룹 자식에 TERM을 보내고 최대 3초의 유예를 준다.
남은 프로세스는 KILL 후 종료 여부를 확인한다. 자식이 상속한 pipe는 정리 뒤 drain한다.
Windows도 부모 조기 종료 시 남은 Job 구성원에게 종료 유예를 적용하고 부모 종료 코드는 보존한다.
native spawn 뒤 시작 관측 콜백이 실패한 경로도 소유 범위를 강제 정리하고 확인한다.
정리를 검증하지 못하면 원래 시작 오류 코드를 포함한 cleanup 불명을 반환한다.
시작을 관측하지 못한 실행에는 가상의 앱 종료 코드를 만들지 않는다.

Unix 새 세션/다른 프로세스 그룹, Docker daemon이나 원격 서비스 등 외부 제어기는
이 소유 범위 밖이다. Unix 제어기에 SIGKILL이 가면 자식이 남을 수 있어 정리를 `unknown`으로
보고한다. Windows Job의 handle 종료 보장은 기존 native Job 경계를 따른다.

macOS와 Linux의 새 실행은 앱 그룹과 readiness 검사 그룹의 OS 식별자를 로컬 실행 기록에
보존한다. `run --replace`, `process stop ID`, `process restart ID`는 제어기가 유실됐을 때
실행 잠금을 획득한 뒤 이 식별자를 검증한다. 관리형 서비스의 이전 기록은 해당 실행이 남긴
서비스 claim과 전용 세션, 시작 시점의 그룹 리더를 대조해 복구할 수 있다. 신호는 검증한
프로세스의 OS 식별자에 보내며 정리를 확인한 뒤 저장한다. 프로세스가 이미 사라진 범위는
신호 없이 정리를 확인한다. 증거가 부족하면 정리를 `unknown`으로 유지한다. 복구를 동반한
교체에서 외부 리스너가 필요한 포트를 점유하면 기존 실행을 정리하기 전에 중단한다.
`control.stop`은 조회 당시 살아 있는 제어기를 통한 제어 가능 여부다.

서비스를 선언한 foreground 명령은 시작 전에 등록과 제어 채널이 준비되어야 한다.
포트 없는 일회성 이름 명령은 등록 단계의 읽기 전용/접근 거부에 한해 추적 없이 실행한다.
직접 `run -- PROGRAM`과 호출자가 별도 실행기를 제공한 경로도 기존 실행 경계를 유지한다.
추적 없는 실행은 process inventory나 원격 stop을 제공하지 않는다. 이미 시작한 명령은
등록·출력·종료 기록 오류 때문에 자동 재실행하지 않는다.

업데이트 전에 시작한 foreground 실행에는 새 ID/제어 채널이 자동으로 생기지 않는다.
해당 실행은 기존 제어기로 종료한 뒤 새 CLI로 다시 실행한다. 새로 시작한 실행의 포트 충돌
안내는 실제 execution ID를 넣은 `process stop` 명령을 제공한다. 실행 ID를 확인할 수 없으면
확인되지 않은 stop 명령을 만들지 않고 제어 주체 확인이 필요하다고 표시한다.

먼저 `web` 이름 명령과 필요한 `local` env를 준비한다.
서버 설정은 [준비 확인 예제](process-readiness.md#설정과-사용)를 참고한다.
아래 명령은 작업별 예시다. Protocol 23 CLI는 생략한 요청 ID를 생성해 `data.request_id`로 반환한다.

```sh
devtools process start web
devtools process start web --dir /projects/app --env local
devtools process list --profile app
devtools process status EXECUTION_ID
devtools process stop EXECUTION_ID
devtools process restart EXECUTION_ID
```

start는 `item`에 실행 ID, profile, instance ID, 디렉터리, 명령, env, 시간과 상태를 반환한다. `changed`는 실행 변경 여부, `replayed`는 같은 요청의 재전송 여부다. `running`은 OS 프로세스의 시작을 뜻한다. 선언한 서비스 준비 검사는 `process check EXECUTION_ID`로 확인하고 `process wait EXECUTION_ID --timeout 30s`로 대기한다. 설정·결과·종료 조건은 [프로세스 준비 확인](process-readiness.md)을 따른다.

list는 `data.items`에 현재 서비스 요약을 반환한다. 실행별 이력은 `--view history`로 선택하고, status는 `data.item`에 단일 실행 정보를 반환한다. start·stop·restart는 `data.item`과 최상위 `data.changed`·`data.replayed`를 반환하며 false도 생략하지 않는다. check·wait의 readiness 보고서와 logs의 `data.content`는 별도 보고서로 유지한다. 공통 형식과 이전 버전의 경로 변경은 [CLI 출력 계약](cli-output.md)을 따른다.

`process status`의 텍스트는 실행 상태, 가능한 제어, 소유 범위 정리, 마지막 readiness 결과부터
보여준다. 값 입력의 전달 기록과 현재 선택을 자세히 보려면 `devtools --format json process status EXECUTION_ID`를 사용한다.

같은 `profile + instance + 명령`이 실행 중이면 같은 실행을 반환한다. env, 값 주입 여부, 로그 설정이 다르면 `process_conflict`다. 실행 정보의 `inject`는 해당 실행을 시작할 때 적용한 값 주입 여부이며, 이전 버전에서 시작한 실행에는 없을 수 있다. 주입 여부를 확인할 수 없는 이전 실행은 env의 명시 선택 여부가 바뀌면 restart가 필요하다. restart는 이전 실행을 종료하고 최신 프로젝트 설정과 값을 적용한 새 실행 ID를 반환하며 `previous_id`로 이전 실행을 연결한다. env를 지정했던 실행은 그 선택을 유지하고, 명령의 기본 env를 따랐던 실행은 현재 기본값을 적용한다. 이전 실행 ID에 대한 stop은 새 실행에 영향을 주지 않는다.

변경 요청 ID는 생략할 수 있고, 재시도에는 `--request-id ID`로 원래 ID를 지정한다. 같은 UUID와 입력은 기존 결과를 반환하며 다른 입력은 `request_conflict`다. 응답이 불확실하면 같은 요청을 재전송하고 실행 ID로 현재 상태를 확인한다. 작업 준비가 10초를 넘으면 `process_pending`과 함께 같은 요청으로 확인하도록 한다. 시작 기록은 남았지만 supervisor가 실제로 사라진 실행은 같은 start 요청의 재시도에서 `interrupted` / `supervisor_lost`로 종결된다. 이 경우 같은 요청 ID로 새 프로세스를 자동 재실행하지 않으며, 새 실행이 필요하면 새 request ID로 start 또는 restart를 실행한다.

일반 종료는 `exited`, 명시적 종료는 `stopped`, 시작 준비 실패는 `failed`다. 종료 코드와 원인 코드를 메타데이터에 기록한다. 재부팅이나 supervisor 손실은 `interrupted`, 살아 있는 supervisor에 접근할 수 없는 상황은 `unknown`으로 조회한다. 다시 시작하려면 명시적으로 start 또는 restart를 실행한다.

supervisor가 살아 있으면 인증 채널을 통해 종료를 요청한다.
Unix에서는 소유한 프로세스 그룹에 TERM을 보내고 3초의 유예 후 남은 자식을 정리한다.
같은 그룹의 자식은 직접 자식이 먼저 종료돼도 정리하지만 새 OS 세션으로 빠져나간 명령에는
별도 수명 관리가 필요하다. Windows에서는 생성 시점에 Job으로 묶은 소유 프로세스에
CTRL_BREAK를 요청하고 3초 후 남은 트리를 종료한다. Job에서의 breakaway는 허용하지 않는다.

`process start/restart`는 실제 시작이 관측되기 전에 실행이 확정 실패하면
`execution_failed`와 종료 코드 126을 반환한다. 실패한 실행 ID와 변경 효과는 남으며,
restart로 기존 실행이 이미 종료됐으면 outage를 보고한다. 같은 UUID는 완료된 실패를
재생하므로 파일을 고쳐도 다시 실행하지 않는다. 상태와 로그를 확인한 뒤 새 시도는
새 요청 ID로 시작한다. 시작이 관측된 단기 프로세스의 종료와 준비 검사 대기는 별개다.
시작 전에 종료 요청으로 끝난 실행은 `process_not_running`이며 성공으로 재생하지 않는다.
실행 결과 불명은 `launch_outcome_unknown`과 `effects:unknown`을 유지한다.
종료가 불확실하면 상태·실제 포트 점유·진단을 확인한다. 저장된 PID만으로 외부 프로세스를 종료하지 않는다.

## 저장된 요청 결과 복구

응답을 놓쳤다면 `process request show UUID` 또는 `project request show UUID`로
원래 요청을 조회한다. 현재 `devtools.toml`이 잘못되거나 없어도 조회하며 실행·준비·
vault 세션 갱신을 하지 않는다. `item.state`는 요청의 `pending`/`completed`이고,
`item.result`는 저장된 원래 결과다. 실패 요청도 조회 자체는 성공할 수 있다.

요청 UUID와 execution ID는 다를 수 있다. 기존 서버를 재사용한 start와 project의
parent UUID는 곧바로 `process status`의 ID로 사용할 수 없다. 저장 결과 안의
execution ID로 현재 상태를 따로 확인한다. 완료 결과의 `running`은 현재 생존 보장이 아니다.

같은 UUID의 mutation 재시도는 입력 동일성 검사를 유지한다. 완료 결과를 검증할 수
있으면 현재 명령 선언·네트워크 준비 전에 재생한다. 기존 기록에 원래 caller 위치나
network metadata가 부족하면 추측해서 실행하지 않고 읽기 전용 요청 조회를 안내한다.
이미 시작된 project child의 readiness는 frozen 실행으로 이어가며, 새 준비가 필요한
child는 현재 설정과 보호 검사를 거친다. proxy 배치의 확정 실패도 같은 child ID로
재생하며 미완료 sibling만 재개한다.

직접 start/restart의 실패 안내는 새 execution의 status를 먼저 제시한다. logs는
캡처가 켜진 실행에만 제시한다. restart의 old/new ID와 서비스 공백은 해당 작업의
기록이며 이후 복구 여부는 현재 status로 확인한다. 완료된 실패는 파일을 고쳐도 같은
UUID에서 재실행하지 않는다. 상태 검토 후 새 시도에 새 UUID를 사용한다.

## 대상과 요청 ID 선택

`EXECUTION_ID`에는 start 응답의 `data.item.id`를 넣는다. 응답이 불확실한 재시도에는
반환된 원래 요청 ID를 `--request-id ID`로 지정한다. 응답 전체 유실에 대비하는 자동화는
실행 전에 명시적 UUID를 생성·보존한다. 오래된 설치본은 schema의 필수 ID 조건을 따른다.

start는 `--dir` 또는 현재 디렉터리의 프로젝트 설정에서 profile을 선택한다.
`process list`의 기본 범위는 현재 프로젝트 디렉터리다. `--profile NAME`은 해당 profile의
모든 위치를 선택하고 `--all-profiles`는 명시적으로 전체 profile을 선택한다.
현재 서비스와 마지막 시도를 구분하며 `--view history`는 실행별 이력을 반환한다.
`--state`, `--command`, `--env`, `--query`, 정렬·시각 조건과 `--limit`/`--cursor`로
탐색한다. 서비스 key는 stop/status의 execution ID로 사용하지 않는다. 실제 ID는
`execution_id` 또는 `active_execution_ids`에서 확인한다. 자세한 예시는
[탐색과 복구 계약](cli-navigation.md)을 따른다.
status·check·wait·logs·stop·restart는 실행 ID로 대상을 선택하므로 프로젝트 밖에서도 사용할 수 있다.

## 프로젝트 서버를 함께 관리하기

protocol 12부터 `project up web api`는 `serve`와 matching proxy 선언이
있는 서버의 도메인·설정된 HTTPS를 자동 준비한다. `--proxy`는 비활성 route까지 다시
준비하며 `--no-proxy` 또는 `--proxy=false`는 준비를 생략한다. 기존 listener를 끄지 않는다.
선택 서버의 포트와 binding을 함께 확정하고 DNS·listener를 준비한 뒤 모든 child를 launch하고
readiness를 기다린다. proxy 모드 restart는 전체 후보를 준비한 다음 기존 실행을 교체한다.
최초 준비와 설정은 [로컬 네트워크 가이드](local-network.md)를 참고한다.

서버 여러 개를 하나의 작업으로 시작하려면 `project up`에 명령 이름을 명시한다.
아래 예시의 `web`과 `api`는 `devtools.toml`에 등록된 이름이다. 모든 명령을 자동으로
시작하지 않으므로 build/test 같은 일회성 명령이 의도치 않게 실행되지 않는다.

```sh
devtools project up web api
devtools project up web api --dir /projects/app --env local --timeout 30s
devtools project status
devtools project status api
devtools project logs web
devtools project restart web api
devtools project restart web --env local --capture-logs
devtools project down api
devtools project down
```

이 project 명령들은 현재 디렉터리 또는 `--dir`에서 찾은 프로젝트의 profile과 실제 루트 경로로
범위를 정한다. 같은 profile을 사용하는 다른 worktree의 실행은 건드리지 않는다.
`status`와 `down`에서 이름을 생략하면 현재 instance의 활성 managed process 전체를
대상으로 하며, 별도 `process start`로 실행한 서버도 포함한다. `project logs COMMAND`는
현재 project instance에서 해당 이름으로 실행 중인 하나의 process를 찾아 보관된 로그를 읽는다. 새 실행은 저장 전에 마스킹한다.
같은 profile의 다른 worktree 실행은 선택하지 않는다. 종료 이력과 종료된 실행의 로그는
`process list`, `process status EXECUTION_ID`, `process logs EXECUTION_ID`로 확인한다.

`up`은 신규로 시작할 명령의 필수 조건과 port/binding을 batch 변경 전에 모두 검사한 뒤 입력 순서대로 시작한다.
같은 프로젝트에서 이미 실행 중인 singleton은 cold-start 검사를 요구하지 않고 기존 process 계층이 재사용 여부와
env·로그 설정 충돌을 판정한다. 실제 새 process를 만드는 경우에는 process 생성 직전 현재 project 설정과 값·port 상태로
같은 preflight를 다시 수행한다. 네트워크 batch에서 재사용 대상으로 고정한 singleton이
준비 전에 종료되면 새 UUID로 다시 요청해야 한다.
`ready` probe가 선언된 명령은 준비 완료까지 기다리고, probe가 없으면 프로세스
시작으로 완료한다. `--timeout`은 명령별 readiness 대기 시간이며 기본 30초, 최대 10분이다. `--env`와
`--capture-logs`는 선택한 모든 명령에 적용된다. 같은 설정으로 이미 실행 중이면 기존 실행을 재사용하고, env나 로그
설정이 충돌하면 `process_conflict`로 보고한다. 명령 이름을 중복해서 입력하면 오류다.

성공 응답은 `data.items`에 명령별 `status`, `changed`, 실행 정보 `item`을 반환하며,
전체 `data.changed`·`data.replayed`도 제공한다. 명령별 status는 `ready`, `running`,
`stopped`, `unchanged`이고, 미완료 항목은 `pending` 또는 `failed`와 `condition`을 갖는다.
일부 명령이 실패하면 stderr의 `project_operation_failed` 오류에
protocol 10에서는 `error.details.facts.outcomes`로 성공·실패·미완료 항목의 이름·상태·ID를,
`causes`로 하위 원인을 반환한다. 이전 빌드는 `error.details.items`를 사용한다. 이미 시작한 서버는
자동으로 종료하지 않는다.

부분 실패나 응답 유실 뒤에는 같은 요청 ID와 같은 입력으로 재시도한다. 완료한
항목은 반복하지 않고 미완료 항목만 이어간다. 시작된 서버의 readiness가 아직
충족되지 않았으면 해당 실행의 준비 검사를 이어간다. 실제 전달할 입력을 고정한 새 실행이
확정 실패하면 같은 UUID에서 새 입력으로 다시 시작하지 않는다. 새 시도에는 새 요청 ID를 쓴다. 변경된 입력에 같은 요청 ID를 사용하면 `request_conflict`다.

확정 실패만 남은 요청은 `inspect_first`와 원본 project/process의 상태·보존 로그
조회 방법을 반환한다. 이때 같은 UUID는 실패 결과 조회이며 복구 실행이 아니다.
확정 실패와 미완료 항목이 섞였으면 같은 UUID로 미완료 항목만 이어가고, 완료한
성공·실패 항목은 반복하지 않는다. 실행 결과가 불명확하면 먼저 상태를 확인한다.
재시도 결과의 `replayed: true`는 기존 작업을 재개하거나 재현했다는 뜻이다.
현재 서버 상태가 필요하면 저장된 작업 결과 대신 `project status`를 조회한다.

`restart`도 최초 호출 시 현재 project instance에서 선택한 command별 active execution ID를
고정한다. 선택한 command가 실행 중이 아니면 새 process를 시작하지 않고 해당 항목을
`process_not_found` 조건으로 보고한다. 같은 요청을 재전송해도 그 뒤 새로 실행된 process를
대상으로 바꾸지 않는다. 각 restart는 기존 `process restart`와 같이 최신 project 설정과 값을
사용한다. 기존 실행을 종료하기 전에 설정·값·실행 파일을 확인하고 실제 입력을 고정해 특정
launcher에 전달한다. 출력 보호 초기화와 실행 승인도 기존 실행을 멈추기 전에 완료한다. 이 단계에서 실패하면 기존 실행은 계속 유지된다. 실제 port
availability처럼 stop 이후에만 확정할 수 있는 조건은 종료 뒤 새 실행 직전에 다시 검사하며, 이
두 번째 검사에서 실패하면 이미 완료된 stop을 되돌리지 않는다. `--env`와 `--capture-logs`를
생략하면 기존 execution의 선택을 유지하고, 명시하면 새 execution에 적용한다. 일부 command만
실패하면 성공한 restart는 유지하며 같은 요청 ID의 재시도는 미완료 command만 이어간다.
readiness가 선언된 command는 `--timeout` 범위에서 다시 준비 완료까지 확인한다.

`down`은 최초 호출 시 정한 실행 ID만 종료한다. 같은 요청의 재전송은 그 뒤 새로
시작된 서버까지 종료하지 않는다. 새로운 종료 작업에는 새 요청 ID를 사용한다.
Profile 데이터를 다른 환경으로 가져오는 절차는 [Profile 관리](profiles.md)를 참고한다.

## 캡처 로그

기본 출력은 버리고 상태와 종료 원인을 보관한다. 출력 보관이 필요한 실행에는 `--capture-logs`를 명시한다.

```sh
devtools process start web --capture-logs
devtools process logs EXECUTION_ID
```

stdout과 stderr는 합쳐서 마지막 1 MiB까지 보관한다. 새 실행은 실제 전달 secret을 stdout/stderr별로 마스킹한 뒤 저장하며, logs는 JSON의 `content`로 저장된 결과를 반환한다. 설정의 raw 예외도 캡처 저장을 우회하지 않는다. [출력 보호의 범위와 한도](output-protection.md)를 확인한다. 과거 로그는 소급해 보호하지 않으며 알 수 없는 token이나 앱이 만든 파일은 필터 범위 밖이다. 종료 후 7일이 지나면 `logs_expired`를 반환하며 정리 대상이 된다. restart는 로그 설정을 이어받는다.

실행 메타데이터와 인증 정보, 선택적으로 수집한 로그는 전역 데이터의 `processes` 아래에 개인 권한으로 저장한다.

## 값 변경 알림과 자동 반영

관리 서버는 선택한 var/sec의 실제 전달 버전이 바뀌면 `value_watch`에 반영
대기 상태를 표시한다. 변경 알림이 유실돼도 주기적으로 확인한다. 잠기면
`verification_pending`으로 표시하고 기존 앱은 계속 실행한다. 상태 확인은
키를 자동으로 해제하거나 세션 만료 시간을 연장하지 않는다.

자동으로 교체할 서버에만 다음 설정을 추가한다. 기본값은 `notify`다.

```toml
[commands.api]
exec = ["pnpm", "run", "dev:api"]
inject = true
env = "local"
values_update = "restart"
```

`process start`나 `project up`으로 실행한 관리 서버에 적용한다. `command run`과
일회성으로 종료된 실행은 반복하지 않는다. 선택하지 않은 값, env override에
가려진 common 값, 같은 값 재등록, 저장 키 재암호화만으로 교체하지 않는다.
변경은 500ms 동안 합치고, 변경이 계속되면 최대 5초 후 현재 목표를 확인한다.

자동 교체는 기존 실행 ID와 입력 목표를 고정한다. 목표당 한 번 시도하며,
기존 서버를 중지하기 전에 실제 새 입력과 launcher를 준비한다. 준비 중 값이
바뀌거나 잠겼으면 기존 서버를 유지한다. 시작 뒤 readiness에 실패하면 해당
상태를 보고하고 저장값을 되돌리지 않는다. 다른 서버의 성공한 실행도 유지한다.

| 응답 필드 | 의미 |
| --- | --- |
| `input_version` | 실행 전에 준비한 입력의 식별 정보. 비밀값을 포함하지 않는다. |
| `value_watch.state`, `reason`, `updated_at` | 마지막으로 관찰한 변경 상태, 원인과 시각. 종료한 실행에서는 마지막 관찰 결과다. |
| `value_watch.goal`, `integrity_verified` | 비교한 입력의 식별 정보와 저장 인증 여부. 잠금 등으로 비교할 수 없으면 `goal`이 없다. |
| `value_apply.state` | 자동 교체 상태. `requested`, `applied`, `failed`, `paused`. |
| `value_apply.reason`, `updated_at` | 자동 교체 상태의 원인과 관측 시각. |
| `value_apply.execution_id`, `request_id`, `next_id` | 원래 실행, 고정한 변경 요청, 교체 실행의 ID. 해당할 때 제공한다. |
| `value_apply.goal` | 적용하려는 입력의 식별 정보. |
| `auto_origin`, `auto_restarts` | 자동 교체를 시작한 원래 실행과 최근 교체 시각. |

`requested`가 된 뒤 90초 동안 완료를 확인하지 못하면 결과 불명으로 일시 정지하고
원래 요청 ID를 유지한다. 실패하면 새 값이 등록돼도 자동 시도를 멈춘다. 성공한 교체도 30초 동안 세 번을
넘으면 멈춘다. 원인을 해결한 뒤 현재 실행에 수동 `process restart` 또는
`project restart`를 실행하면 새 시도를 시작한다. 응답이나 담당 프로세스가
사라져 결과를 확인할 수 없을 때도 자동 반복하지 않는다. 저장 성공, 실제 전달,
readiness와 외부 서비스 인증 성공은 서로 다르다.

진단할 때는 `values uses`로 선언과 실제 전달을 구분하고, `process status EXECUTION_ID`의
최상위 `values`, `item.value_watch`, `item.value_apply`를 함께 확인한다. `notify`에서
`pending`은 변경 알림이며 실패가 아니다. 잠금 때문에 `verification_pending`이면
기존 앱의 환경이 회수되거나 값이 반영됐다는 뜻도 아니다. 필요한 명시 해제 뒤 상태를
다시 조회한다. 이미 실패·일시 정지한 자동 시도가 저절로 재개된다고 가정하지 않는다.

준비 오류는 실행 파일·선택·권한·입력 문제를 해결한 뒤 수동으로 재시도한다. 이전 앱을
중지한 뒤 실패했다면 현재 활성 실행과 `next_id`를 먼저 확인한다. 결과가 `unknown`이면
PID만 보고 종료하거나 새 UUID를 반복 발급해 중복 실행하지 않는다. 저장값을 자동으로
되돌리는 대신, 운영자가 현재 상태를 확인하고 다음 start/restart를 명시적으로 선택한다.
