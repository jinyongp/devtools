# CLI 출력 계약

[문서 목록](README.md) · [설치와 첫 실행](../README.ko.md)

이 문서는 현재 소스의 CLI protocol v33 입력과 출력 규칙을 설명합니다.
이전 v0.22.3은 protocol v5입니다. 이전 protocol 전환과 JSON 경로 변경은
아래 마이그레이션 절에 정리했습니다. 저장 파일 형식은 CLI protocol
버전과 별개이며, `devtools.toml`에는 버전 필드를 두지 않습니다.

Protocol 23의 목록 범위·필터·페이지와 실행 가능한 복구 안내는
[탐색과 복구 계약](cli-navigation.md)을 따릅니다. `process list`의 기본 목록은
현재 서비스이며 실행 이력은 `--view history`로 선택합니다.

Protocol 24는 foreground 실행을 기존 process 조회·제어에 연결합니다. 실행의
`mode`, `control`, `cleanup` 공통 필드와 `stopping` 상태, `process list --mode`를
제공하며 구체적인 실행 schema를 process/project 응답에서 공유합니다.
`process_cleanup_unknown`은 제어기 손실 등으로 정리 완료를 확인할 수 없다는 뜻이며
실패/효과 불명을 유지합니다. [실행 수명과 제어 계약](processes.md)을 따릅니다.
Envelope 버전은 1이며 기존 요청 UUID·revision·출력 소유권 규칙을 유지합니다.

Protocol 25의 `project status`는 실행 기록과 서비스 claim, TCP 리스너 및 실제 제어 가능 여부를
함께 반환합니다. `complete`, `observations`, `diagnostics`, `next_actions`로 부분 조회를 명시하며
기존 `items`는 현재 실행 기록입니다. 충돌 안내는 인증된 제어가 확인된 실행의 stop 또는
범위를 보존한 project status를 제공합니다. [프로세스 안내](processes.md)를 따릅니다.
오래 걸리는 일반 명령의 공통 진행 UI는 텍스트 stderr 전용이며 JSON에는 추가 데이터를 쓰지 않습니다.
입력과 foreground 프로그램 출력 중에는 일시 중단합니다.
[진행 표시의 명령별 범위와 계약](cli-progress-coverage.md)을 따릅니다.

Protocol 29는 `devtools.toml`의 Compose 대상(`commands.NAME.compose`, `proxies.NAME.compose`,
`[compose]`, `[ingress]`)을 추가합니다. `command list`와 `command inspect`의 각 명령은 `mode`
(`host` 또는 `docker`)와 `compose`(`{ service }` 또는 `null`)를 반환합니다. 호스트에 설치한
바이너리는 Compose 대상을 실행하지 않고 `docker_mode_required` 오류와 함께 공식 이미지의
`devtools` 서비스에서 실행할 `docker compose exec devtools dvt ...` 수동 단계를 안내합니다.
[Docker 모드 설정](configuration.md#docker-모드-compose-대상)을 따릅니다.

Protocol 31은 vault의 값을 외부 공급자와 주고받는 `values pull`, `values push`,
`values status`, `values unlink`를 추가합니다. 새 오류 코드는 `provider_*`, `sync_conflict`,
`value_not_supported`, `key_still_in_vault`, `push_incomplete`, `push_outcome_unknown`입니다.
[외부 공급자에서 값 받기](cli-contract.md#외부-공급자에서-값-받기-values-pull)를 따릅니다.
`values list`는 variable과 secret을 한 목록으로 조회합니다.
기존 명령에서는 저장소 오류만 달라집니다. 디스크가 가득 찼거나 쓰기가 막힌 경우
메시지 끝에 [원인 문장](#저장소-오류의-원인-문장)이 붙고, `retry`는
`after_dependency_change`, `remedies`는 그 원인을 푸는 다음 행동입니다.
잠금 파일을 열지 못한 network 작업은 `canceled` 대신 `io_error`로 반환합니다.

Protocol 32는 대시보드의 명령과 출력 필드를 없앱니다. `dashboard` 명령, `doctor`의 대시보드 항목,
업데이트 결과의 `dashboard` 필드가 더는 없습니다.

Protocol 33은 다른 컴퓨터에서 명령을 실행하는 설정(`[remote]`, `commands.NAME.run_on`, `inputs`,
`outputs`)과 `run --on`, `remote check`, `remote attach`, `remote stop`을 추가합니다.
`command list`, `command inspect`, `command explain`의 각 명령은 `run_on`, `inputs`, `outputs`를
반환합니다. `remote check`는 `data.items`에 컴퓨터마다 `state`(`ready`, `not_set`)와 연결 정보를,
`remote stop`은 `data.item`과 명령이 그때까지 돌고 있었는지를 `data.changed`로 반환합니다.
`remote attach`는 `run`처럼 명령의 출력과 종료 코드를 그대로 전달합니다. 새 오류 코드는
[진단 계약](diagnostic-contract.md#다른-컴퓨터에서-실행한-명령의-오류)에 정리했습니다.
사용하는 방법은 [다른 컴퓨터에서 명령 실행하기](remote.md)를 따릅니다.

## 변경 요청 ID

Protocol 23 CLI의 변경 요청용 `--request-id`는 선택입니다. 생략하면 실행할 때
새 UUID를 한 번 생성하고 성공의 `data.request_id`, 실행 오류의
`error.details.target.request_id`로 반환합니다. JSON·text·대화형 여부와 관계없이
동일하며 stdin이나 별도 확인을 요구하지 않습니다. 출력 실패 뒤에도 오류를 전달할
수 있으면 같은 ID를 보존하고, 변경 결과가 불확실하면 `inspect_first`를 유지합니다.
명시적 ID는 기존 명령의 정규화 계약을 유지합니다. 예를 들어 vault rewrap은 소문자로 반환합니다.

응답 유실 뒤에는 원래 ID와 동일한 입력으로 `--request-id ID`를 지정해 재시도합니다.
응답 전체를 잃어도 복구해야 하는 자동화는 실행 전에 명시적 UUID를 생성·보존합니다.
새 요청은 옵션을 생략하면 새 ID를 받습니다. CLI는 실패한 변경을 자동 재실행하지 않습니다.
오래된 설치본은 ID를 요구할 수 있으므로 해당 명령 schema의 `required`를 확인합니다.

조회용 `values execution status --request-id ID`와 `process/project/values request
show ID`의 ID는 기존 요청을 선택하므로 자동 생성하지 않습니다. Revision, apply digest,
expected-run과 인증 조건은 계속 필요합니다. Guarded 값 변경은 `--if-match` 또는 `--revision`을 지정할 때
ID를 생성하며, guard 없는 기존 값 변경의 출력은 유지합니다. Preview·check는 저장된
요청을 만들지 않습니다. Bundle/import preview의 API 검증에 사용한 ID도 소비하지 않습니다.
준비된 복구·적용 안내는 동일 요청을 보존하도록 실제 ID를 포함할 수 있습니다.
도메인 API의 명시적 요청 ID 계약은 바뀌지 않습니다.

## 출력 종류 확인

`devtools schema COMMAND`의 `data.output_mode`와 `data.presentation`을 함께 확인합니다.
`output_mode`는 stdout의 소유권, `presentation.formats`는 구조화 결과의 표시 형식입니다.

`devtools --format auto|text|json COMMAND`의 루트 옵션이 `DEVTOOLS_FORMAT`보다 우선합니다.
둘 다 없으면 auto이며, 알려진 agent 신호나 non-TTY stdout에서는 JSON, 일반 터미널에서는
text입니다. 명시한 auto도 환경변수보다 우선합니다. 빈 환경값은 미설정이고 나머지 값은
소문자 세 값만 허용합니다. 잘못된 format·중복 root 옵션은 JSON stderr invalid_argument/2입니다.
선택된 유효 flag가 있으면 잘못된 환경값은 무시합니다. 임의 agent 변수 설정·새 TOML 필드는 없습니다.

```sh
devtools --format json command list
devtools --format text command list > commands.txt
```

자동 감지는 권한·신원·샌드박스 판정이 아닙니다. agent 변수가 사람의 자식 셸에 상속되거나
알려지지 않은 agent가 PTY를 쓰면 추론이 틀릴 수 있으므로 안정적인 소비자는 JSON을 명시합니다.
`CI`, `TERM`, 샌드박스 변수는 agent 신호로 사용하지 않습니다.

| `output_mode` | 해당 명령 | stdout |
| --- | --- | --- |
| `json` | 조회·변경·진단 | 선택된 JSON envelope 또는 text |
| `json` + machine-only presentation | `schema`, `config schema` | 항상 JSON |
| `text` | `help`, 인자 없는 호출, `--help`·`-h` | 사람이 읽는 도움말 |
| `artifact` | `completion bash`, `completion zsh`, `completion fish`, `completion powershell` | 생성한 셸 스크립트 원문 |
| `passthrough` | `command run`, 별칭 `run` | 자식 출력 stream; 실행별 출력 보호 적용 |

devtools 옵션 위치의 `--help`는 텍스트 도움말을 반환합니다. `devtools run --help`는
devtools 도움말입니다. 자식 프로그램의 도움말은 protocol v5에서
`devtools run NAME -- --help`로 요청하며, protocol v6에서는 `devtools run NAME --help`도
같이 동작합니다. 자식 출력에는 실행별 출력 보호 정책을 적용합니다.
내부 자동완성 요청인 `__complete`는 공개 명령 카탈로그에 포함하지 않는 줄 단위 프로토콜입니다.

생성물은 그대로 파일에 저장할 수 있습니다. 실행 명령은 stdout/stderr를 JSON으로 감싸지 않고 종료 코드를 보존합니다. 새 실행의 non-TTY 출력 보호와 raw 예외는 [실행 출력 보호](output-protection.md)를 따릅니다.

```sh
# 파일에 저장할 스크립트 원문
mkdir -p ~/.config/fish/completions
devtools completion fish > ~/.config/fish/completions/devtools.fish

# 등록된 명령의 출력은 JSON으로 감싸지 않음
devtools command run test
```

`output_schema`는 JSON 성공 응답의 `data`를 설명합니다. 텍스트·생성물·자식 프로세스 출력에는 적용하지 않으므로 이 세 종류의 명령에는 `output_schema`를 제공하지 않습니다.

## 성공과 실패

구조화 결과는 성공 시 stdout, devtools 실패는 stderr에 선택한 형식으로 출력합니다.
아래 envelope 계약은 JSON 표현에 적용합니다. 성공에는 항상 `data`가 있고 `error`는 없습니다.
결과가 없는 경우에도 `data` 필드 자체를 생략하지 않습니다.

```json
{"schema_version":1,"ok":true,"data":{"items":[]}}
```

JSON 실패는 `data` 대신 `error`를 제공합니다. `error.code`는 분기에 사용하고 `message`는 설명으로 사용합니다. protocol 10부터 공통 `details`를 항상 제공합니다.

```json
{"schema_version":1,"ok":false,"error":{"code":"command_not_found","message":"The selected project command is not defined.","details":{"operation":"command run","phase":"validate","target":{"kind":"command","name":"dev:web"},"sources":[],"reason":"command_not_found","facts":{},"checks":[],"causes":[],"primary_cause_id":null,"remedies":[],"retry":"after_input_change","effects":"none"}}}
```

도움말·artifact·run의 devtools 오류도 선택된 형식을 사용하고 native stdout은 변환하지 않습니다.
schema 오류는 JSON이며 명시 `--format text`로 정상 schema를 요청하면 실행 전 JSON 입력 오류로
거절합니다. 기존 parser가 help로 해석한 `schema --help`와 `config schema --help`는 text 도움말입니다.
모든 argv에서 help를 검색하지 않으므로 기존 unknown option/child 경계를 유지합니다.
stdout 선택이 JSON이면 stderr만 TTY여도 JSON 오류입니다. 기존 prompt나 자식 stderr 뒤에 진단이
올 수 있어 stderr 전체가 하나의 JSON이라는 보장은 없습니다. 자식 보호 정책·exit/signal은 유지합니다.

`ok: true`는 요청을 처리했다는 뜻이지 진단 대상이 정상이라는 뜻은 아닙니다. `doctor`의 `data.ready`, `process check`의 `data.readiness.ready`, 작업 검사의 `valid` 등은 별도로 확인해야 합니다. 기존 종료 코드와 진단 판정 규칙은 유지합니다.

`schema_version`은 1이고 `protocol_version`은 33입니다. 현재 대상의 `edit_token` 또는
미리보기의 `apply_token`을 `--if-match`로 전달합니다. 기존 전체 조건과 함께 지정하면
입력 오류입니다. `revision_conflict`와 `config_revision_conflict`에서
`details.facts.condition_kind`는 `target`, `preview`, `revision` 중 하나입니다.
확정된 충돌은 안내에 따라 다시 조회합니다. 결과를 모르면 원래 UUID와 동일한 입력으로
재전송합니다. 28에서 29로 변경된 내용은
[Docker 모드 설정](configuration.md#docker-모드-compose-대상), 27에서 달라진 점은
[protocol v28 마이그레이션](#protocol-v28-마이그레이션), 26에서 달라진 점은
[protocol v27 마이그레이션](#protocol-v27-마이그레이션)을 확인하세요.

v23은 현재 서비스·실행 이력 분리, 명시적 목록 범위·필터·정렬·페이지·text 열 선택,
`ready`/`needs_input`/`manual` 복구 행동과 공유 압축 이력 저장을 추가합니다.
[탐색과 복구 계약](cli-navigation.md)을 함께 확인하세요.

v22는 `init`의 선택적 profile과 `profile_source`/`profile_presence`, `doctor --storage [--fix]`,
업데이트의 `binary_changed`/`storage` 결과, 실패한 중첩 조회의 안전한 `diagnostic`을 추가합니다.
저장소 전환은 명시적 doctor와 설치 업데이트 coordinator가 수행하며 일반 조회가 이전 schema를 변환하지 않습니다.
`version`과 `schema`의 `data.protocol_version`에서 확인합니다. TOML·저장소·private wire
버전은 별개입니다. format 지원 여부는 숫자 추측 대신 discovery의 `global_options`로 확인하세요.

## text 표시

text는 같은 한 번의 public 결과에서 사용자의 판단과 다음 행동에 필요한 정보를 고릅니다.
JSON 필드를 재귀적으로 펼치는 것이 기본 화면은 아닙니다. 전체 진단과 확장 필드는 JSON에 유지합니다.
오타는 입력과 교정 후보를 바로 안내하고, 일반 오류는 설명과 필요한 복구 행동만 표시합니다.
parser offset·target 구조·`effects:none`·`retry:after_input_change` 같은 machine 정보는 생략합니다.
부분 변경·결과 불명확·동일 request ID 재시도는 문장으로 안내하고 필요한 UUID를 보존합니다.

`command list`는 이름과 전체 실행 내용을 한 번씩 나열합니다. 반복되는 기본 설정·빈 환경·
`Item N / Details`·argv 개수 요약은 표시하지 않습니다. 값 주입·bundle·serve·출력 보호처럼
실행에 영향을 주는 비기본 설정은 해당 명령 옆에 짧게 표시합니다. 상세 설정은 `command inspect`로 봅니다.
페이지형 목록은 `Commands for devtools`처럼 제목에 선택한 프로필을 표시합니다. 적용한
필터와 현재 페이지의 개수 요약을 한 번씩 표시합니다. 페이지가 더 있으면 현재 범위와
조건을 담은 `Next` 명령을 제공합니다. 정렬 열이 보이면 열 제목에 방향을 표시합니다.
전체 프로필을 조회하는 기본 화면은 현재 페이지의 프로젝트 행을 프로필순으로 모으고 전역 행은
별도 표에 표시합니다. 각 프로필 내의 행과 전역 행은 조회 순서를 유지합니다. `--sort`,
`--order`, `--columns`를 지정하면 화면도 조회 순서를 따릅니다. 페이지 경계와 커서는
공통 조회 결과를 따릅니다.
기본 목록은 한 항목 한 행의 비교 표를 사용합니다. 좁은 화면에서 선언한 보조 열을 생략할
수 있습니다. 표시하는 ID, cursor, URL은 자르지 않습니다.
미리보기·재전송·변경 없음과 task의 lifecycle/completion/execution은 구분합니다.

실패 화면은 직접 원인, Profile/Directory/Environment/Bundle/Mode, 관련 리소스,
수정 위치, 중요한 효과와 미확인 검사, Next 순서로 표시합니다. 관련 사실의 Port는 Owner보다
항상 먼저입니다. 소유자를 검증할 수 없으면 같은 Owner 위치에 구체적인 이유를 표시합니다.
도구가 정상이면 성공 row와 선언 위치를 실패 화면에 반복하지 않습니다. 선행 조건 때문에
검사하지 못한 도구는 하나의 Unverified checks 문장으로 묶습니다.

proxy 목록은 라우트의 Host / Route, Port, Listener, State를 비교하고 라우트 수와 상태를
함께 요약합니다. 사라진 등록 경로는 Missing locations에 표시합니다. 라우트 수는 실제
라우트 행만 집계합니다. hosts 파일에 매핑이 빠진 라우트는 State에 원인을 표시하고
해당 매핑을 검토할 명령을 안내합니다.
task 목록과 mutation은
전체 spec/plan/history를 자동 첨부하지 않으며, 명시한 document/context 조회만 본문을 표시합니다.
미리보기 여부는 changed와 독립적인 dry_run으로 판정합니다. restore/import/teardown은
apply digest를 생략한 기본 호출도 Preview입니다.

완성된 Next 행동은 설명 아래의 독립된 한 줄을 전체 복사할 수 있습니다. prompt·번호·SGR·
삽입 개행·말줄임 없이 필요한 shell 인용을 적용합니다. Unix POSIX/Fish 표현이 다르면
shell label을 윗줄에 나눠 표시하고 Windows는 PowerShell 대상입니다. action의 `effect:read` 같은
분류 메타데이터는 생략하며 남은 필수 입력은 `Requires`와 command template으로 안내합니다. 남은 필수 입력이나
원 token을 보존할 수 없는 control/native 전달 조합은 실행 가능한 것처럼 표시하지 않습니다.

오류는 대상과 원인을 첫 문장에 함께 표시합니다. 입력이 빠지거나 잘못된 경우 명령 정의에
유한한 허용값이 있으면 바로 안내합니다. 이 정적 표시 정보는 JSON 진단을 변경하지 않습니다.
도움말 명령 앞의 상투적인 설명과 별도의 `Command` 대상 행은 생략합니다. 하나의 실행 줄에는
셸 라벨을 붙이지 않고, 셸별 인용 결과가 달라 여러 줄이 필요할 때만 셸 이름을 표시합니다.
필요한 복구 설명, 부분 적용 여부, 재시도 ID와 설정 파일 위치는 유지합니다.

`Details`라는 포괄적인 구획은 사용하지 않습니다. 전용 화면은 명령 목적별 필드와 중요한
미확인 상태·경고를 표시하며 전체 공개 데이터는 JSON에 보존합니다. 업데이트는 `Updated devtools to VERSION.` 또는
`Devtools VERSION is already installed.`로 결과를 알리고, 별칭 생성·충돌·실패가 있을 때만
추가 문장을 표시합니다.

실제 출력 stream이 TTY이고 ANSI를 지원할 때 제목은 중립적인 bold, 명령 이름과 필드 label은
기본 전경색을 사용합니다. 색상은 오류·경고·실행 상태에 한정하고 `Next` 같은 구획 제목이나
모든 명령 이름을 색칠하지 않습니다. exec와 개수 같은 보조 정보만 dim으로 낮춥니다.
비기본 실행 설정과 복구 명령은 dim으로 낮추지 않습니다. 빈 environment는 `common`으로 안내합니다.
non-TTY·TERM=dumb·지원 관측 실패는 plain입니다. 비어 있지 않은 NO_COLOR는 전경색을
끄고 bold/dim은 유지합니다. 중요 경고·ID·복구 행동은 dim으로 숨기지 않습니다.
표는 테두리 없이 왼쪽 정렬하고 열과 label/value 사이에 두 칸을 둡니다. 구획 안의 내용과
표의 행에 딸린 설명은 들여씁니다. 일반 보고서 표가 화면에 들어가지 않으면 각 항목을
label과 값으로 풀어 표시합니다. 비교용 목록은 이름과 핵심 열을 같은 행에 유지합니다.
긴 필드 이름이나 값은 다음 줄에 둘 수 있으며 ID와 경로는 그대로 보존합니다.
복사 명령은 두 칸 들여쓰고 장식하지 않습니다.
오류는 빨강, 경고·미확인은 노랑, 확인된 완료는 초록, 진행·미리보기는 청록이며 상태 단어나
접두사에만 적용합니다. 의미 없는 아이콘·박스·대문자 상태 배너를 추가하지 않습니다.
시각은 실행한 PC의 시간대와 차이를 붙여 `2026-12-31 04:53:23+09:00`처럼 초까지 표시합니다. 이 값은
`--since`와 `--until`에 그대로 쓸 수 있습니다. 시간대는 운영체제 설정을 따르고 `TZ`로 바꿀 수 있습니다.
JSON의 시각과 사용자가 저장한 값·설정에 들어 있는 시각은 바꾸지 않습니다.
색·공백·열 정렬은 machine 파싱 계약이 아니므로 자동화는 `--format json`을 사용하세요.
text 렌더 실패 시 기존 오류는 전체 escaped public 진단과 원 종료 코드를 보존합니다.
성공 결과를 표시할 수 없으면 internal_error/1, 인코딩·쓰기 실패는 io_error/1이며
성공 handler 반환 뒤 새 출력 오류는 effects:unknown/retry:inspect_first입니다. 자동 재실행하지 않습니다.

실행 준비 중 사용자 취소는 `canceled`와 종료 코드 130, 준비 기한 초과는
`deadline_exceeded`와 종료 코드 3으로 구분합니다. 저장이 완료된 뒤 도착한 취소는
확인된 성공 결과를 덮어쓰지 않습니다. 이미 만료된 실행 입력은
`input_snapshot_expired`와 종료 코드 3으로 거부합니다. 게시 중 실패는 저장소 복구 규칙을 따르며,
실패 응답만으로 변경이 없었다고 판단하지 않습니다.

## JSON 데이터 구조

목록은 `items` 배열로 반환합니다. 결과가 없으면 `null`이나 필드 생략 대신 `[]`를 사용합니다. 기존 페이지네이션이 있는 명령은 `next_cursor` 등 해당 명령의 메타데이터를 함께 반환합니다. 페이지네이션이 없던 명령에 새 페이지네이션을 추가하지는 않습니다.

단일 리소스는 `item`에 둡니다. `profile`, `revision`, 조회에 부가되는 `paths` 등은 리소스와 구별되는 최상위 메타데이터입니다. `task next`처럼 빈 선택이 정상인 명령은 `item: null`을 반환합니다. 조회할 명령이 없는 `command inspect`처럼 기존에 오류였던 경우는 계속 오류입니다.

```json
{
  "schema_version": 1,
  "ok": true,
  "data": {
    "profile": "app",
    "items": [
      {"name":"test","exec":["go","test","./..."],"inject":false,"env":"","serve":[]}
    ]
  }
}
```

수정 명령은 `changed`를 리소스 바깥에 둡니다. 리소스를 반환하는 수정은 `item`과 함께 제공하고, 값 등록·해제처럼 확인 응답만 필요한 수정은 `changed`와 대상 범위만 반환합니다. 반환 형식을 맞추기 위해 secret 값이나 불필요한 리소스를 추가하지 않습니다.

```json
{"schema_version":1,"ok":true,"data":{"profile":"app","changed":false}}
```

`changed: false`도 항상 명시합니다. `init`, 포트 할당, 값 등록, 이미 복구한 정리 항목 등에서 변경이 필요 없으면 false입니다. 파일을 항상 새로 저장하는 `backup configure`, 백업·키 생성, 실행 파일을 교체하는 `update`는 성공 시 true입니다.

요청 ID로 재시도를 지원하는 명령에는 `replayed`도 명시합니다. 동일 요청의 재전송이면 최초 결과의 `changed`를 유지하면서 `replayed: true`를 반환합니다. 따라서 재시도 결과의 `changed: true`를 새로운 변경이 한 번 더 수행됐다는 뜻으로 해석하면 안 됩니다. 재시도를 지원하지 않는 명령에 임의의 `replayed` 필드를 붙이지 않습니다.

진단·계획·다중 대상 작업은 의미를 가진 보고서 필드를 유지합니다. 예를 들어 `doctor`는 `checks`, 작업 관계는 `nodes`·`edges`, 복구 계획은 `targets`, 포트 정리는 `removed`·`retained`를 사용합니다. 단일 값 조회인 `var get`의 `value`·`metadata`, 로그 조회의 `content`도 그대로입니다. `schema --all`은 명령 카탈로그 문서이므로 그 안의 `commands`를 유지합니다.

## 명령군별 적용 범위

| 명령군 | 데이터 구조 |
| --- | --- |
| `command`, `env`, `variable`, `secret`, `bundle` 목록 | `items`; 해당하는 경우 `profile` |
| `command inspect`, `project inspect` | `item`; `profile` 또는 `paths` 메타데이터 |
| `init` | `item`, `changed` |
| `port`, `instance` 목록·단일 조회 | `items` 또는 `item` |
| 포트 할당, instance 이름·위치 변경 | `item`, `changed` |
| 포트 해제, instance 제거 | `changed` |
| `port prune` | `removed`, `retained`, `changed` 보고서 |
| `process` 목록·상태·변경 | `items`, `item`, 또는 `item`·`changed`·`replayed` |
| `process check/wait/logs` | readiness 또는 로그 보고서 |
| `vault status`, init/recover/lock/unlock | 각각 `item`, `item`·`changed`; 상태 조회는 키를 해제하지 않음 |
| `vault rewrap` | `item`, `request_id`, `changed`, `replayed`; 같은 root key의 보호 변경 |
| `bundle set/rename/remove` | `profile`, `bundle`, `revision`, `changed`, `replayed` |
| `secret generate` | `profile`, `changed`, `revision`, `replayed`; 해당하면 값 없는 `warnings` |
| `values revision` | `profile`, `env`, 불투명 문자열 `revision`, `integrity_verified` |
| `values request show` | `profile`, 저장된 요청 결과 메타데이터 `item` |
| `values execution prepare/approve/deliver/cancel/report` | `profile`, `item`, `changed`, `replayed`; `item.revision`은 실행 record의 정수 |
| `values execution status/list` | 각각 `profile`·`item`, `profile`·`items`·`next_cursor` |
| `values runner address` | `root_id`, `vault_id`, `runner_id`, `instance_id`, `endpoint`, `protocol`, `redaction_protocol` |
| `values runner show/register/unregister` | `profile: ""`, `item`; 변경에는 `changed`, `replayed` 추가 |
| `values list` | `variable list`, `secret list`와 같은 형태; `items`에 두 종류가 함께 있고 각 항목의 `kind`로 구분 |
| `values inspect`, `values uses` | 각각 `profile`·`env`·`selection`·`values`, `profile`·`items`; 원문 없는 관찰 보고서 |
| `values pull`, `values push` | `profile`, `env`, `provider`, `remote`, `link_created`, `dry_run`, `applicable`, `changed`, 값 없는 `items`(`key`·`kind`·`state`·`action`·`reason`), `next_actions`; 해당하면 `warnings` |
| `values status` | `profile`, `complete`, 연결별 `items`(`provider`·`env`·`remote`·`last_synced_at`과 값 없는 `keys`), `next_actions`; vault가 잠겨 있으면 `complete: false` |
| `values unlink` | `profile`, `env`, `provider`, `unlinked`, `changed`, 공유를 멈춘 `items`(`key`·`kind`), `next_actions`; 연결이 있었으면 `remote`. `changed`가 true인데 `remote`가 없으면 읽을 수 없는 연결 기록을 통째로 지운 것 |
| `proxy` 목록·상태·변경 | `items`, `item`, 또는 `item`·`changed`·`replayed` |
| `backup keygen/configure/create`, inspect | 각각 `item`·`changed`, `item` |
| `backup restore` | 복구 계획·적용 보고서와 `changed`·`replayed`; 미리보기는 둘 다 false |
| `profile list`, `profile inspect`, `profile diff` | 각각 `items`, `item`, `left`·`right`·`different`와 메타데이터 차이 보고서 |
| `profile transfer prepare` | 공개 `recipient`를 담은 `item`, `changed` |
| `profile export` | `item`, `changed` |
| `profile import` | `item`, `digest`, `target_exists`, `diff`, `changed`, `replayed`, `safety_backup`; 미리보기는 변경하지 않음 |
| `backup status` | 공개 설정 상태를 담은 `item` |
| `project status` | `profile`, `directory`, 현재 실행 `items`, 서비스 `observations`, `complete`, `diagnostics`, `next_actions` |
| `project logs` | 활성 실행 `id`, `command`, 보관된 `content` (새 실행은 저장 전 마스킹) |
| `project up/restart/down` | `action`, `profile`, `directory`, 명령별 `items`, `changed`, `replayed` |
| `cleanup archives`, apply, restore/purge | 각각 `items`, `items`·`changed`·`replayed`, `item`·`changed` |
| `cleanup preview` | 계획 ID·만료 시각·`items`·`retention` |
| `task`·workstream·validation | 기존 `item`·`items`와 리비전·변경·재시도 메타데이터; context·tree·export·검사는 보고서 |
| `diagnostics` | 전체 로컬 subsystem의 안전한 metadata 상태 보고서와 `ready`·`issues` |
| `version`, `update`, `import`, `doctor`, `schema` | 각 기능의 보고서; `update`와 `import`는 변경 여부 포함 |

## protocol v28 마이그레이션

vault key 접근 실패의 원인별 안내, 터미널의 자동 OS 확인, `devtools update` 뒤 안내를
추가합니다. envelope 1, 저장소 schema, 공개 오류 코드(`key_access_denied`,
`key_interaction_required`, `key_backend_locked`, `key_backend_unavailable`, `vault_locked`)와
기존 안내 argv는 유지합니다. 일반 명령은 계속 OS 확인 창을 스스로 띄우지 않습니다.

- `details.reason`: `key_access_denied`에 `os_approval_required`(OS 승인이 필요함),
  `os_prompt_not_completed`(요청한 확인이 끝나지 않음), `os_access_denied`(OS가 접근을 거부함),
  `unknown`이 추가됩니다. 알 수 없는 원인은 `unknown`이며 기존 소비자는 무시해도 됩니다.
- 대화형 확인을 기다리다 시간이 지나면 `key_backend_unavailable`의 `details.reason`이
  `interaction_timeout`이고, `vault unlock --interactive`를 다시 실행하라는 안내를 포함합니다.
  늦게 승인해도 이미 포기한 요청은 거부되어 vault는 잠긴 채 남습니다.
- 안내의 `remedies`: OS 승인이 필요한 거부는 `vault unlock --interactive`를, native
  `vault init`·`vault rewrap` 실패는 해당 명령의 `--interactive`를 제안합니다. Windows
  DPAPI는 `--interactive`를 무시하므로 거부를 `os_access_denied`로 분류하고 확인 안내를 하지 않습니다.
- `--no-interactive`: `vault init`, `vault unlock`, `vault rewrap`에 추가됩니다. `--interactive`와
  함께 쓰면 `invalid_argument`입니다.
- 동작 변경: 명시적 `vault unlock`, native `vault init`, native `vault rewrap`은 stdin·stdout·stderr가
  모두 포그라운드 터미널이고 출력이 text이며 agent·CI가 아닐 때 `--interactive` 없이도 OS 확인을
  허용합니다. `--interactive`는 터미널 없이도 허용하고 `--no-interactive`는 금지합니다.
  JSON·파이프·agent·CI 호출과 그 밖의 명령은 이전처럼 확인을 요청하지 않습니다.
- `update`: 결과에 선택 필드 `next_actions`가 추가됩니다. macOS에서 Keychain vault의
  실행 파일이 바뀐 경우에만 `vault unlock --interactive`를 담습니다(저장소 준비가 남은
  오류에서는 `remedies`). 업데이트가 직접 확인을 요청하거나 key session을 끝내지 않습니다.

## protocol v27 마이그레이션

프록시 기록 소유권 정리와 upstream 실패 진단을 추가합니다. envelope 1, 저장소 schema,
daemon control 버전, `proxy logs`와 기존 필드는 유지합니다.

### 새 명령

`proxy prune [--listener NAME] [--owner KEY]... [--route-ref KEY]... [--apply DIGEST --request-id UUID]`는
더 이상 없는 라우트의 hosts 매핑과 활성 기록을 지웁니다. 선언은 바꾸지 않습니다.

- `data.item`은 `digest`, `selection`(`listener`, `owners`, `route_refs`), `hosts_owners`,
  `activations`, `excluded`입니다. 각 항목은 `kind`(`hosts_owner`, `activation`, `route`), `key`,
  `profile_name`, `directory`, `listener`, `hosts`, `status`, `exposure_ids`와 해당할 때
  `route_ref`를 가집니다. `excluded` 항목에는 다음 행동 `remedies`가 있을 수 있습니다.
- `--apply` 없는 호출은 `dry_run: true`이며 적용할 `next_actions`를 제공합니다. 지울 기록이
  없으면 `next_actions`는 `[]`입니다. 적용 결과는 `item`, `changed`, `replayed`, `request_id`입니다.
- 기본 선택은 `listener_superseded`, `listener_missing`, `route_inactive`, `route_undeclared`,
  `instance_missing`, `global_missing`입니다. 선언된 라우트의 `route_inactive` 활성 기록은
  `proxy down` 상태이므로 남깁니다. `location_missing`, `config_unavailable`, `config_invalid`,
  `unrecognized`는 `--owner` 또는 `--route-ref`로 지정할 때만 지웁니다. `current`와 `pinned`는
  지우지 않으며, 기록이 없는 지정 키는 `status: "not_found"`로 표시합니다.
- 미리보기 뒤 기록이 바뀌면 `stale_preview` 또는 `request_conflict`, 적용 중 공유가 라우트를
  고정하면 `pinned`입니다. 알 수 없는 `--listener`는 `listener_not_found`입니다. 중단된 적용은
  같은 요청 UUID와 digest로 재개합니다.

`proxy errors [--listener NAME | --all]`는 daemon이 시작한 뒤 집계한 upstream 실패를 읽습니다.

- `data`는 `available`, `started_at`, `written_at`, `dropped`, `items`,
  `other_listener_failures`, `next_actions`입니다. 집계를 읽을 수 없으면 `available: false`,
  `items: null`이며 실패가 없었다는 뜻이 아닙니다.
- 항목은 `pool`, `route`, `host`, `proxy`, `listener`, `port`, `category`, `failure`, `count`,
  `first_seen`, `last_seen`, `last_elapsed`, `last_method`, `episodes`와 해당할 때 `listener_id`,
  `exposure_id`, `phase`, `status`, `last_attempts`, `last_wait`, `last_family`를 가집니다.
- 실패 category는 `connection_refused`, `connection_reset`, `connect_timeout`,
  `address_unavailable`, `reused_connection_closed`, `unexpected_eof`, `response_aborted`,
  `upgrade_failed`, `client_protocol_error`, `other`입니다. `client_canceled`, `backend_status`,
  `connect_retried`, `ipv6_only_backend`는 `failure: false`입니다.
- 실패 라우트에 대한 `next_actions`는 최대 3개이며 `state: "manual"`, 빈 `argv`와 설명
  `message`를 제공합니다.

### 조회에 추가되는 필드

기록이 해당하지 않으면 아래 선택 필드를 생략합니다.

- `proxy hosts status`: `owners`(`owner`, `hosts`, `classification`), 지울 고아가 있으면
  `orphaned_records`(`hosts_owners`, `activations` 개수)와 `proxy prune` 안내. 보류 중인 hosts
  변경이 막는 매핑이 있으면 개수와 안내를 내지 않습니다. 소유 상태를 읽을 수 없으면 `owners`를
  생략하고 복구 안내만 유지합니다.
- `diagnostics`의 network 영역: `orphaned_records`와 관련 `remedies`. 이 영역의 listener와
  `proxy status` 항목에는 어떤 라우트·활성 기록·공유도 쓰지 않으면 `unused: true`가 있습니다.
- `doctor`: 현재 프로젝트에 고아가 있으면 `proxy_records` check(`status: "fail"`,
  `reason: "orphaned_proxy_records"`, `required: false`). `ready` 판정은 바뀌지 않습니다.
- `proxy list`: 활성 시점 이후 선언이 달라진 라우트의 `activation_drift`(`listener`, `host`,
  `dns`, `config`)와 `proxy up` 안내. 서빙은 바꾸지 않습니다. 디렉터리가 없는 등록 위치에
  기록이 남으면 `instance move` 다음에 `proxy prune --route-ref` 안내를 제공합니다.
- `cleanup preview`: 해당하면 `next_actions`. `cleanup apply`, `port prune`, `instance remove`:
  제거한 위치의 네트워크 기록이 남으면 `network_records`(개수)와 `next_actions`. 이 명령들은
  hosts를 쓰지 않습니다. `instance move` 안내는 새 디렉터리가 필요하므로 `argv`가 비어 있고
  `required_inputs`가 있습니다.

### 동작 변경

- `proxy teardown`은 지금 선택한 listener가 서비스하는 라우트를 고릅니다. 이전 listener 이름이
  남은 활성 기록만으로는 고르지 않습니다. 선언에서 해석되지 않는 라우트는 활성 기록의
  listener로 고르며 `--all`은 모든 활성 기록을 포함합니다. `routes`는 비활성화할 라우트이고,
  `route_details`(`route_ref`, `profile_name`, `directory`, `status`, `effective_listener`,
  `reason`: `effective_listener`, `all`, `activation_record`)와 `orphaned_routes`를 추가합니다.
  text의 라우트 동작은 `Deactivate`입니다. 이전 버전이 저장한 요청의 재전송에는 두 필드가
  없을 수 있습니다.
- `proxy stop`과 `proxy teardown` 뒤에 실행 중인 listener와 공유가 없으면 daemon도 종료합니다.
  마지막 listener를 멈춘 `proxy stop`의 `daemon_running`은 `false`입니다.
- 아래 proxy 동작은 새 daemon에 적용됩니다. `devtools update`와 script installer는 실행 중인
  daemon을 교체합니다([설치 문서](install.md)). binary만 바꾼 경우에는 공유를 중지하고
  `proxy restart --all`을 실행하세요.
- `proxy hosts remove`는 listener나 환경 입력 없이 라우트의 기록된 매핑을 지웁니다. 선언에 없는
  라우트는 `route_not_found`와 `proxy prune` 미리보기 안내를 반환합니다.
- proxy가 만든 502와 전달할 수 없는 Upgrade header·본문의 400에는
  `X-Devtools-Proxy-Error`와 `Server-Timing`이 있습니다. host의 loopback 요청에는 category가,
  공유·원격 요청에는 `proxy`라는 표식만 있으며 port와 명령을 보여주지 않습니다. backend가
  보낸 `X-Devtools-Proxy-Error`는 제거합니다.
- 연결 거절은 dial 단계에서 최대 2초 다시 시도하고, `127.0.0.1`이 거절하면 `::1`도 씁니다.
  1 MiB를 넘거나 길이를 모르는 HTTP/1 본문은 한 번만 연결합니다.
  유휴 backend 연결은 1초 뒤 버립니다. 세부 조건은 [HTTP proxy 전달 계약](proxy-design.md)을
  따릅니다.

## protocol v26 hosts 계약

- `proxy hosts status`의 `item.state`는 `none`, `before`, `after`, `diverged`,
  `unavailable`이다. `pending`은 장부가 읽히면 boolean이고 판독 실패 시 null이다.
  승인할 수 있는 단계가 있을 때만 `digest`와 `next_actions`의 실행 명령을 제공한다.
- `status`의 `changes`는 관리 매핑의 소유자별 등록 변경이다. `status`와
  `preview`에 선택적으로 표시하는 `file_changes`는 실제 hosts 파일에서 추가하거나
  삭제할 관리 매핑이다. 이 배열이 비어 있으면 주소 변경 없이 관리 구획을 정리한다.
- `proxy hosts recover`가 복구를 기록하면 `item.method`는 `apply_saved`, `finalize`,
  `rebase` 중 하나다. 대화형 복구에서 보류 작업이 없으면 `item.state`가 `none`이다.
  `item.os_write`의 `performed`, `not_performed`, `unknown`은 요청의 OS 효과를
  나타낸다. 재생 응답은 저장된 결과의 효과를 보여 준다. `request_id`는 복구 호출이며
  `item.origin_request_id`는 확인된 원래 작업이다. 새 hosts apply/remove에는 선택적
  `data.os_write`가 있다.
- 새 `proxy up`의 `prepared: true`는 확인 시점 준비 상태다. 완료 영수증에는
  당시 필드가 보존된다. `changed`는 확정된 자원 효과를 의미한다.
- 영향받는 라우트에 선택적 `dns_issue`를 제공한다. 실패에서 `details.facts.hosts`와
  `details.facts.outcomes`는 확인된 원래 단계와 부분 효과를 전달한다.
  `details.target.request_id`는 실패한 현재 호출이다.

## protocol v20 마이그레이션

공개 task/workstream/validation 조회에 `--query-cache-dir PATH`가 추가됩니다.
절대 private 경로를 지정하고 cursor를 잇는 모든 실행에서 같은 디렉터리를 사용합니다.
Linux/macOS의 정상 초기화된 task 저장소는 데이터와 잠금이 읽기 전용이어도 조회할 수 있습니다.
새 page/graph snapshot은 쓰기 가능한 캐시가 필요합니다. 초기화·복구 안내와 범위는
[작업 가이드](tasks.md)를 따릅니다. envelope·저장소·cursor 포맷은 바꾸지 않습니다.

## protocol v19 마이그레이션

`process request show UUID`와 `project request show UUID`는 현재 TOML 없이
저장된 요청을 읽습니다. `item.state`는 `pending` 또는 `completed`이며 저장 결과가
있으면 `item.result`를 반환합니다. 완료된 실패도 조회 자체는 성공합니다.
이 조회는 작업을 재개하거나 vault 세션을 갱신하지 않습니다. 저장 결과는 당시의
결과이므로 현재 상태는 결과의 execution ID로 `process status`를 확인합니다.
같은 UUID의 mutation 재시도는 원래 입력 동일성 검사를 계속 적용합니다.
envelope 1과 기존 receipt fingerprint는 유지합니다.

## protocol v18 마이그레이션

`process start/restart`의 실행 전 확정 실패는 `execution_failed`와 exit 126을
반환합니다. 저장된 완료 실패도 같은 UUID에서 같은 실행 결과로 재생합니다.
`facts.state`, `outage`, `previous_id`, `changed`, `replayed`로 시작 실패와 이미
발생한 종료 효과를 확인합니다. 결과 불명은 `launch_outcome_unknown`을 유지합니다.
시작 전 중단된 실행은 `process_not_running`을 반환하고, 불명 효과는 project 집계에서도
`unknown`을 유지합니다.
`project up/restart`의 완료 실패는 `inspect_first`와 상태·로그 조회를 안내하고,
미완료 항목이 남으면 같은 UUID로 해당 항목만 이어갑니다. Task 전방 move와 anchor는
add 이전에도 기본 순서 membership을 사용하며 순서 중복을 저장하지 않습니다.
envelope 1, 요청 fingerprint, 영수증·Task journal 저장 형식은 유지합니다.

## protocol v17 마이그레이션

오류의 `facts`에 `operation_index`, `edit_operation`, `reference_id`,
`observed_exact`, `rule_id`, `options`를 추가합니다. edit 오류의 JSON 경로와
config operation의 실제 실패 분기·기대/관측 타입을 보존합니다.
`observed_exact:false`는 제한된 읽기로 확인한 최소 크기이며 전체 크기가 아닙니다.
정적 옵션 충돌은 프로젝트·파일·인증 조회 전에 같은 규칙으로 검사합니다.
JSON 제어 입력의 `--file path --stdin=false`는 파일을 선택하며 빈 파일 경로는 거절합니다.
envelope 1, 업무 저장 형식과 요청 fingerprint는 유지합니다.

## protocol v16 마이그레이션

`cleanup preview`에 `retention`을 추가합니다. `verification`이 `verified`일 때
유형·수명 상태·범위별 `buckets`가 파일 수, 논리 항목 수, 물리 bytes와
`cleanup_eligible`·이유를 제공합니다. 같은 파일을 여러 유형에 합산하지 않습니다.
중복 legacy receipt는 파일 수·bytes에는 각각 포함하고 논리 요청은 한 번 셉니다.
`scope:root`인 query cache는 profile 필터와 별개입니다. 인증 불가·손상·identity 변경·
2초 협력적 예산 초과는 `verification_pending`이며 부분 합계는 생략합니다.
`authenticated`는 보호된 메타데이터를 인증한 결과이고 `public_metadata`와
`legacy_metadata`는 기존 공개/legacy receipt 검증 규칙을 뜻합니다. payload의
`record_verified`는 참조 record를 인증하고 private 파일 크기만 확인했다는 뜻입니다.
집계는 secret payload를 복호화하거나 삭제하지 않습니다. expired payload는 현재
cleanup archive 대상이 아니며 인증된 변경에서 정리합니다. spent·기한 없는 receipt와
unknown record는 재실행 방지를 위해 유지합니다. 실제 syscall은 hard deadline이 아닙니다.
기존 preview의 복구·cache 저장 동작, envelope 1과 업무 저장 형식은 유지합니다.

## protocol v15 마이그레이션

- 항상 JSON이던 일반 구조화 명령의 기본값을 auto로 전환합니다. JSON의 data/envelope는 유지합니다.
- root-prefix `--format`과 `DEVTOOLS_FORMAT`, 응답당 `global_options`와 명령별 `presentation`을 추가합니다.
  기존 `--output auto|redacted|raw`는 자식 stream 보호 옵션으로 그대로입니다.
- old/new CLI를 함께 다루는 consumer는 자식 환경에 DEVTOOLS_FORMAT=json을 지정해
  `schema version`을 먼저 조회합니다. global_options에 root-prefix format/json 지원이 있을 때만
  후속 호출에 `--format json`을 붙입니다. 지원 여부를 알아내려고 mutation을 실패/재시도하지 않습니다.
- 사용자 설정·저장된 요청/replay·fingerprint에 format을 넣지 않습니다. 표시 전환은 같은 업무
  UUID를 다른 요청으로 만들지 않고, 자식 실행·도움말·completion/private wire도 재포장하지 않습니다.

## protocol v14 마이그레이션

현재 소스는 `vault rewrap`을 추가합니다. 명시한 기존·대상 backend와 UUID로 같은
root key의 암호 또는 native 보호를 바꿉니다. 입력·재시도 절차는
[로컬 secret 보호](secret-protection.md#암호와-보호-방식-바꾸기)를 따릅니다.

vault 상태의 `item.rewrap`은 pending 작업이 있을 때만 제공되는 선택 필드입니다.
`request_id`, 선택적 `from_backend`·`backend`, `slot_published`, `completed`,
`integrity_verified:false`를 포함하며 인증 증명이 아닙니다. pending 복구 오류는 기존
`details.target.request_id`, `retry:same_request`, 범위가 유지된 `remedies`로 재개를
안내합니다. 실패의 `effects:unknown`을 무변경으로 해석하지 않습니다.

`config schema`의 응답과 공개 output schema도 protocol 14로 일치시킵니다.
이전 output schema의 잘못 남은 `protocol_version.const:10`에 의존한 consumer는
실제 CLI의 schema를 다시 읽어야 합니다. 설정 파일에는 버전 필드를 추가하지 않습니다.

내부 키 세션 protocol은 4이며 CLI가 이전 세션을 퇴역시키고 새로 연결합니다.
보호 변경 후 이전 세션 키·실행 ticket은 다시 사용할 수 없습니다. 수동 잠금은 유지하고
저장 형식과 envelope `schema_version`은 1을 유지합니다. 실행 중인 앱 환경과 이전
키 사본의 회수는 제공하지 않습니다.

## protocol v13 마이그레이션

진단·후속 argv는 실제 profile/env/bundle과 선택된 isolation root를 유지합니다.
direct 실행 실패는 해당 executable과 원래 argv 위치를 가리킵니다. 다른 장치의
transfer 준비처럼 목적지가 별도인 행동에는 원 저장소 root를 붙이지 않습니다.

strict consumer는 Facts의 `expected_kind/actual_kind`, `expected_type/observed_type`,
`import_items`, `limit_kind/observed/limit`와 `sources.kind: dotenv`를 허용해야 합니다.
dotenv의 확인된 line만 있을 때 column은 생략합니다. redaction 관찰량은 실패 지점의
정규화된 개수·byte·state·output 수이며 전체 secret 수를 뜻하지 않습니다.

`values execution status`는 execution ID와 `--request-id` 중 정확히 하나를 받습니다.
help의 syntax 예시는 placeholder를 포함할 수 있습니다. 상태형 명령은 `workflow`에
설명된 선행 조회와 새 UUID/동일 입력 재시도 구분을 따릅니다.
envelope 1, 버전 없는 TOML, vault/profile 저장 형식과 request replay는 유지합니다.
복구·effects의 의미는 [진단 계약](diagnostic-contract.md)을 따릅니다.

## protocol v12 마이그레이션

`run`, `process start`, `project up`은 matching served proxy를 기본 자동 준비합니다.
기존 포트 실행을 유지하려면 `--no-proxy` 또는 `--proxy=false`를 사용하세요.
`--proxy`는 matching route를 요구하며 disabled route도 재활성화합니다.
옵션은 run의 이름 앞에 둡니다. 두 flag를 동시에 주면 값과 관계없이 오류입니다.
기존 실행과 restart는 기록된 모드를 유지하며 구 UUID는 기존 계약으로 재현합니다.
새 UUID의 준비 의도는 고정되므로 auto/on/off 변경 시 `request_conflict`입니다.
envelope 1, 버전 없는 TOML, daemon control 2, task·registry 저장 형식은 유지합니다.
설정과 예외는 [로컬 네트워크 가이드](local-network.md)를 따릅니다.

## protocol v10 마이그레이션

설정 편집, 설명과 진단은 [설정 가이드](configuration.md), [doctor](doctor.md),
[공통 진단 계약](diagnostic-contract.md)을 따릅니다. envelope는 1을 유지합니다.

| 대상 | protocol v10 |
| --- | --- |
| `config` | inspect/check/schema/fmt/edit/migrate와 tool/preset 편집 제공; 수정·삭제는 revision 필요 |
| `command` | add/update/remove/rename/explain 제공; 기존 조회·실행 유지 |
| 오류 | `details.operation/phase/target/sources/reason/facts/checks/causes/remedies/retry/effects` 공통 구조 |
| 실행 파일 누락 | `executable_not_found`, 종료 127; 다른 독립 검사 결과도 `checks`에 보존 |
| `doctor` 기본 범위 | 전체 명령; 결과는 공통 `checks`, 명령별 `commands[].checks`, `summary` |
| 검사 상태 | pass/fail/unknown/not_applicable; 확인하지 못한 상태를 성공으로 간주하지 않음 |
| `doctor --check` | 미준비·미확인 시 종료 3, 전체 보고서는 `error.details.report` |
| 하위 원인·부분 성공 | `causes`와 `facts.outcomes`; 이전 `details.items`를 읽던 consumer 변경 필요 |
| remedy | `effect` 추가: read/config_write/value_write/system_write |
| help/schema | 명령 예제와 JSON `body_example` 제공 |

기존 legacy requirements 파일은 계속 읽습니다. 새 registry 필드와 혼합하면 거절하며,
변환은 `config migrate`의 preview digest와 source revision으로 명시 승인합니다.
설치본의 protocol과 명령 존재를 확인한 뒤 consumer를 전환하세요.

## protocol v9 마이그레이션

값·env·import 변경에 `--revision`·`--request-id` 쌍을 선택적으로 전달하면
기존 결과에 `revision`, `replayed`가 추가됩니다. 쌍을 생략한 기존 호출의
출력 필드는 유지합니다. `values revision`은 값 없는 편집 기준을,
`values request show UUID`는 저장된 결과 메타데이터를 반환합니다.
set의 `--create-only`는 두 guard가 모두 있어야 사용할 수 있습니다.
key-session 프로토콜 3과 저장 형식 1은 유지합니다.

`values execution` 결과의 `delivery_state`와 `execution_state`는 별개입니다.
`delivered`는 수신 확인이며 앱 실행·값 사용·외부 인증 성공을 뜻하지 않습니다.
원문 값·패턴·키 세션 ticket은 공개 결과에 없습니다. 원래 요청의 replay와 현재 status가
다를 수 있으므로 [복구 계약](secret-automation.md#recover-an-uncertain-delivery-or-execution)을 따릅니다.

## protocol v8에서 유지하는 규칙

공통 envelope는 `schema_version: 1`을 유지합니다. `diagnostics.paths.source`와
`diagnostics.platform.isolation`이 추가되고, 실패한 `issues`에는 안전한 저장소
`details`가 추가될 수 있습니다. 엄격한 응답 파서는 설치본의 schema를 다시 조회하세요.
저장 파일 형식, 기존 저장소 오류 코드·메시지·종료 코드는 유지합니다.
task·저장소 잠금의 기한 초과는 `deadline_exceeded`/3으로 통일하고,
명시적 취소는 계속 `canceled`/130으로 반환합니다.

저장소 오류의 `details`는 다음 공통 진단 규칙을 따릅니다. 기능별 `remedies`,
부분 결과 등의 기존 필드는 함께 보존합니다.

| 필드 | 의미 |
| --- | --- |
| `domain` | 실패가 발생한 기능 영역: `tasks`, `values`, `services` 등 |
| `operation` | 최초 확인된 실패 작업: `create_directory`, `open_file`, `validate_wal_checksum` 등 |
| `resource` | 경로 대신 대상 역할: `data_root`, `task_store`, `query_cache` 등 |
| `reason` | 원인 분류: `access_denied`, `invalid_storage`, `unexpected_acl`, `disk_full` 등. devtools가 만든 상태가 자체 일관성 검사를 통과하지 못하면 저장소 손상과 구분해 `internal_invariant`. 분류 근거가 없으면 `unknown` |
| `os_error`, `os_error_domain` | 원본 OS 오류가 있는 경우에만 숫자와 `win32`/`errno`를 제공 |

예를 들어 유지보수 잠금을 준비하다 data 폴더 생성이 거부되면 다음처럼 반환합니다.

```json
{"schema_version":1,"ok":false,"error":{"code":"storage_error","message":"Cannot access private task storage. Access was denied.","details":{"domain":"tasks","operation":"create_directory","resource":"data_root","reason":"access_denied","os_error_domain":"win32","os_error":5}}}
```

### 저장소 오류의 원인 문장

text 출력에는 `reason`이 보이지 않으므로, 사용자가 devtools 밖에서 풀어야 하는
원인은 메시지 끝에 한 문장으로 붙입니다. 기능별 `remedies`나 `retry`가 이미 있으면
그대로 둡니다.

| `reason` | 메시지에 붙는 문장 | 다음 행동 |
| --- | --- | --- |
| `disk_full` | `The disk is full.` | 공간을 비우고 다시 실행 |
| `sharing_violation` | `Another program is using the file.` | 그 프로그램을 닫고 다시 실행 |
| `read_only` | `The location is read-only.` | devtools 저장소면 `devtools doctor --storage`로 위치 확인, 사용자가 고른 파일·폴더면 쓸 수 있는 위치 선택 |
| `access_denied` | `Access was denied.` | devtools 저장소면 `devtools doctor --storage`로 위치 확인, 사용자가 고른 파일·폴더면 접근 허용 |
| `path_too_long` | `The path is too long.` | 더 짧은 경로 선택 |

오류에는 실제 경로, 원본 OS 오류 문자열, ACL 원문, 저장된 값·키·credential을
추가하지 않습니다. 실제 경로는 `project inspect` 또는 `diagnostics.paths`에서 확인하세요.
`paths.source`는 `isolated_root`, `windows_known_folder`, `user_directories` 중 하나입니다.
집계 호출자가 기본 경로와 다른 경로를 전달하면 `provided`로 표시합니다.
Windows `platform.isolation`은 현재 프로세스 토큰으로 확인한 `appcontainer`,
`restricted`, `unrestricted` 또는 `unknown`입니다. `unrestricted`는 모든 호스트
정책이나 외부 제한이 없다는 보장이 아닙니다. 다른 OS에서는 `unknown`을 반환합니다.

조회와 diagnostics는 일관성 확보를 위해 저장소·잠금 디렉터리와 잠금 파일을 만들 수
있습니다. 파일 쓰기가 전혀 없는 동작으로 해석하지 마세요. 오류 개선을 위해 세션 해제,
ACL 교정이나 저장소 자동 전환을 수행하지 않습니다.
Windows Known Folder는 격리 환경에서 별도 경로를 반환할 수 있으므로 빈 목록의 저장소
출처도 확인하세요. 오류 5만으로 특정 ACL이나 샌드박스 규칙을 원인으로 단정하지 않습니다.
AppContainer에서 Known Folder 기본 저장소를 선택하면 `platform.limitations`에
`appcontainer_known_folder_store`가 포함됩니다. 별도 저장소 범위를 알리는 정보이며
그 자체로 `ready: false`가 되지는 않습니다. 명시적 격리 저장소에는 이 표시를 붙이지 않습니다.
AppContainer의 저장소 생성·ACL 검증 정책은 [Windows 안내](windows.md#storage-and-processes)를
따릅니다. 해당 identity 정책이 있어도 호스트 샌드박스가 접근을 거부할 수 있습니다.

Windows 패키지 신원이 있는 프로세스에서 기본 저장소를 선택하면
`packaged_windows_default_store`가 포함됩니다. 패키지 신원 확인에 실패하면
`windows_package_identity_unknown`으로 표시합니다. 두 표시는 건강 실패가 아니며,
실제 파일의 재지정 여부를 확정하지 않습니다. `unrestricted`여도 패키지의
AppData 재지정이 적용될 수 있으며, 같은 논리 경로가 같은 물리 저장소를
보장하지 않습니다. 패키지 이름과 사용자 SID는 출력하지 않습니다.

`windows_storage_path_aliases`는 기존 구조 항목의 핸들에서 관측한 최종 경로와
고정한 data 루트 아래의 예상 경로가 다르다는 뜻입니다. 패키지 신원과 독립적으로
확인하며, 경로 문자열을 보안 판정에 사용하지 않습니다.
`windows_storage_mapping_unobserved`는 검사할 항목이 없거나 일부 메타데이터를
확인하지 못했다는 뜻입니다. 고정 항목만 검사하므로 표시가 없다는 이유로 모든
파일의 위치나 기존 데이터 연속성을 보장하지 않습니다. 두 표시 모두 `ready`를
바꾸지 않으며, [Windows 저장소 안내](windows.md#storage-and-processes)를 따릅니다.

## protocol v7 마이그레이션

CLI protocol v7은 Windows 지원과 함께 도입되었습니다. `version`/`schema`의
`data.protocol_version`이 7이고 envelope `schema_version`은 1입니다.
`diagnostics`에 필수 `platform` 객체가 추가되고 `completion`의 공개 shell 목록에
`powershell`이 추가됩니다. 설치된 binary의 schema를 다시 조회하세요.
`run`의 child 인자 경계·출력 모드 이름과 버전 없는 `devtools.toml`은 v6와 같습니다.
현재 소스의 출력 보호는 같은 `passthrough` 모드에서 non-TTY stream을 기본 마스킹하므로
이 모드를 byte 무변경 보장으로 해석하지 마세요. vault·bundle 지원은 protocol 번호만으로
판정하지 말고 설치한 CLI의 해당 명령 schema를 확인하세요.

## protocol v6 마이그레이션

`command run`과 별칭 `run`, `cmd run`은 명령 이름을 기준으로 인자를 나눕니다. devtools 옵션은 이름 앞에서 해석하고, 이름 뒤의 토큰은 모두 실행 프로그램에 전달합니다. 공통 envelope와 JSON 응답 구조, 저장 파일 형식은 그대로입니다.

| 대상 | Protocol v5 | Protocol v6 |
| --- | --- | --- |
| `version`, `schema` | `data.protocol_version: 5` | `data.protocol_version: 6` |
| 이름 명령의 devtools 옵션 | `devtools run test --env local` | `devtools run --env local test` |
| 이름 명령의 추가 인자 | `devtools run test -- --watch` | `devtools run test --watch`; 기존 구분자 형식도 지원 |
| 실행 프로그램의 도움말 | `devtools run test -- --help` | `devtools run test --help` |
| 직접 프로그램 실행 | `devtools run --env local -- PROGRAM ARG...` | 동일 |

기존 스크립트에서 명령 이름 뒤에 둔 `--env`, `--profile`은 이름 앞으로 옮기세요.
이름 뒤에 남겨 두면 실행 프로그램에 그대로 전달됩니다. 다른 명령의 옵션 위치는
바뀌지 않습니다. `devtools version`과 `devtools schema command run`으로 설치한 빌드를
확인하고, 업데이트 뒤에는 해당 계약을 다시 조회하세요.

## protocol v5 마이그레이션

Protocol v4 자동화 중 profile transfer 입력·discovery를 사용하는 코드는 다음 계약을
함께 변경해야 합니다. 공통 envelope `schema_version`은 1로 유지되고 generic
`backup` command 계약은 바뀌지 않습니다.

| 대상 | Protocol v4 | Protocol v5 |
| --- | --- | --- |
| `version`, `schema` | `data.protocol_version: 4` | `data.protocol_version: 5` |
| 기본 transfer 시작점 | 대상에서 `profile transfer prepare` 후 recipient를 원본으로 전달 | 원본에서 바로 `profile export`; 터미널은 passphrase prompt |
| non-interactive export | recipient 기반 | `--passphrase-file` 또는 `--passphrase-stdin`; recipient 방식은 advanced mode |
| `profile import` 기본 | prepared local identity | passphrase archive는 prompt; recipient archive는 prepared identity |
| explicit import key | `--identity-file` | 기존 recipient archive용 `--identity-file`; passphrase는 `--passphrase-file`/stdin |
| safety archive | import identity recipient로 암호화 | 현재 import와 같은 방식(passphrase 또는 recipient)으로 암호화 |
| transfer 파일 이동 | encrypted archive 하나 | encrypted archive 하나; destination preflight 불필요 |
| transfer 오류 | identity/recipient 중심 | `passphrase_required`, `passphrase_mismatch`, identity 오류, `output_exists` 등을 구분 |

passphrase는 argv나 환경변수 입력으로 제공하지 않습니다. interactive export는 두 번,
interactive import는 한 번 echo 없이 입력합니다. 자동화에서는 regular file 또는 piped
stdin을 사용합니다. `profile transfer prepare`, `--recipient`, `--recipient-file`,
`--identity-file`은 recipient 기반 전송에서 파일에 맞는 혼합 키 또는 기존 X25519 키를 지정합니다.

## protocol v4 마이그레이션

Protocol v3 자동화 중 profile transfer 입력·discovery를 사용하는 코드는 다음 계약을
함께 변경해야 합니다. 공통 envelope `schema_version`은 1로 유지되고 backup command
계약은 바뀌지 않습니다.

| 대상 | Protocol v3 | Protocol v4 |
| --- | --- | --- |
| `version`, `schema` | `data.protocol_version: 3` | `data.protocol_version: 4` |
| 대상 기기 준비 | 사용자가 `backup keygen`으로 identity/recipient 파일 관리 | `profile transfer prepare`가 private identity를 내부 보관하고 공개 recipient만 반환 |
| `profile export` recipient | configured backup recipient로 생략 가능 | `--recipient` 또는 `--recipient-file` 중 정확히 하나 필수 |
| `profile export` output | configured backup directory로 생략 가능 | 생략 시 `./<profile>.age`; backup 설정을 사용하지 않음 |
| `profile import` identity | `--identity-file` 필수 | 생략 시 prepared local transfer identity 사용; explicit file은 override |
| 기존 profile 교체 | configured backup directory/recipient로 safety backup | import identity의 recipient와 private transfer recovery directory로 safety archive 생성 |
| transfer 복구 안내 | backup 설정 중심 오류 | `recipient_required`, `transfer_identity_missing`, `transfer_identity_invalid`, `output_exists` 등 transfer-specific error와 structured remedy |

정상 기기 간 이동은 대상에서 prepare한 공개 recipient 문자열을 원본에 전달하고,
원본에서 생성한 encrypted archive 하나만 대상에 복사합니다. Private identity는 대상
기기를 떠나지 않습니다. 기존 archive 또는 외부 키 관리 자동화는
`--recipient-file`·`--identity-file`을 계속 사용할 수 있습니다.

## v0.15.0용 protocol v3 마이그레이션

Protocol v2의 자동화는 import 입력과 doctor 응답을 함께 변경해야 합니다.
출력 종류와 envelope 버전은 바뀌지 않습니다.

| 대상 | Protocol v2 | Protocol v3 |
| --- | --- | --- |
| `version`, `schema` | `data.protocol_version: 2` | `data.protocol_version: 3` |
| `profile import` 미리보기 | 별도 단계 없음 | 파일·identity만 전달하면 `digest`, `target_exists`, 메타데이터 `diff`를 반환하고 변경하지 않음 |
| `profile import` 적용 | `--request-id UUID`로 즉시 적용 | `--apply DIGEST --request-id UUID`를 함께 전달 |
| 기존 profile 교체 | `--replace`로 명시 | 미리보기 후 적용에 `--replace` 추가; 안전 백업과 stale 검사는 유지 |
| doctor check | 선택적 문자열 `remedy` | 항상 배열 `remedies`; 원소는 `argv`, `required_inputs`, `message` |
| 반복 positional | 선언한 개수로 제한 | 마지막 인자의 `repeatable`; schema의 `args.items`와 help의 `<command...>`로 표현 |

`profile list/inspect/diff`와 `backup status`는 저장된 데이터를 조회합니다.
`project up/status/logs/restart/down`은 프로젝트 범위의 managed process 명령입니다. 세부 사용법은 [Profile 관리](profiles.md),
[백업](backup.md), [프로세스 관리](processes.md), [doctor](doctor.md)를 참고하세요.

protocol v3의 Project lifecycle 부분 실패는 stderr 오류의 `details.items`에서 확인합니다.
protocol v10에서는 `details.facts.outcomes`와 `details.causes`를 사용합니다.
이미 성공한 서버는 유지합니다. 같은 입력과 요청 ID로 재시도하면 완료 항목을 반복하지
않고 미완료 작업을 이어가므로, `replayed: true`인 재개 응답이 항상 최초 부분 결과와
동일한 것은 아닙니다. 완료된 작업의 재전송은 저장된 완료 결과를 반환합니다.

## v0.13.0에서의 마이그레이션

이전 JSON 키를 새 키와 중복해서 반환하지 않습니다. CLI를 파싱하는 스크립트는 해당 경로를 함께 변경해야 합니다.

| 대상 | 이전 | protocol v2 |
| --- | --- | --- |
| CLI machine contract | `protocol_version: 1`; 일부 schema 응답에만 노출 | `protocol_version: 2`; 모든 `schema` 응답에 노출. envelope `schema_version`은 1 유지 |
| `version` | `data.version`, `data.commit` | 기존 필드 + `data.protocol_version` |
| `command list` | `data.commands` | `data.items` |
| `env list` | `data.envs` | `data.items` |
| bare/group `schema` | `data.commands` | `data.items`; `schema --all`은 그대로 |
| `command inspect` | `data.command` | `data.item` |
| `project inspect` | `data.project` | `data.item`; `data.paths`는 그대로 |
| `init` | flat 설정 필드, `created` | `data.item` 안의 설정, `data.changed` |
| port·instance 단일 조회·수정 | flat 리소스 필드 | `data.item` 안의 리소스 |
| port allocate/release, instance remove | `created`·`released`·`removed` boolean | `data.changed` |
| `process status` | flat 실행 정보 | `data.item` |
| proxy 상태·변경 | flat 서버 정보 | `data.item`; 수정의 `changed`·`replayed`는 최상위에 항상 제공 |
| backup 단일 리소스 반환 | flat 메타데이터 | `data.item`; 쓰기는 `changed` 추가 |
| `cleanup apply` | `data.archives` | `data.items`, `data.changed` |
| cleanup restore/purge | flat 보관 항목 | `data.item`, `data.changed` |
| schema 명령 메타데이터 | `stream_output` | `output_mode`; 비JSON 출력의 `output_schema` 제거 |
| 알 수 없는 도움말 대상 | stderr 텍스트 | stderr JSON 오류 |

등록된 프로젝트의 명령 이름만 추출하려면 다음처럼 사용합니다. `jq`가 설치되어 있어야 합니다.

```sh
devtools command list | jq -r '.data.items[].name'
devtools env list | jq -r '.data.items[]'
```

JSON 포맷 자체가 비밀 값을 마스킹해 주는 것은 아닙니다. 새 실행의 자식 stream과 캡처 로그에는 [실행 출력 보호](output-protection.md)를 적용합니다. 과거 로그나 앱이 직접 만든 파일까지 소급해 보호하지는 않습니다.
