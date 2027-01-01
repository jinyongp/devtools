# 변수·secret과 명령 실행

[문서 목록](README.md) · [설치와 첫 실행](../README.ko.md)

프로젝트에 profile을 연결하고 변수·secret·env를 관리해 명령에 전달하는 가이드다.
예시는 `devtools`가 PATH에 있는 환경을 전제로 한다.
설치본의 기능은 [version·schema 확인 방법](README.md#check-feature-availability)을 따른다.

- [프로젝트 연결](#profile과-프로젝트-연결), [env 만들기](#env-생성과-삭제).
- [일반 변수](#일반-변수-variable--var), [secret 등록](#민감한-변수-secret--sec), [함께 보기](#변수와-secret-함께-보기-values-list), [dotenv 가져오기](#기존-dotenv-파일-가져오기-import).
- [값 묶음](#재사용할-값-묶음-bundle), [메타데이터와 사용처](#값-메타데이터와-사용처-values).
- [직접·이름 명령 실행](#프로젝트-명령-command), [추가 인자 전달](#이름-명령에-추가-인자-전달).

포트와 URL은 [포트 가이드](ports.md), 서버 수명 관리는 [프로세스 가이드](processes.md),
JSON 형식·오류·protocol 전환은 [CLI 출력 계약](cli-output.md)을 따른다.

## 사용 목적

devtools는 개인용 개발 도구를 하나의 CLI로 제공한다. macOS, Linux, WSL 및 Windows 네이티브에서 사용자와 에이전트가 같은 CLI로 같은 데이터를 관리한다. Windows OS trust/untrust는 대화형 확인이 필요하며 [Windows 지원 한계](windows.md)를 따른다.

프로젝트는 일반 환경변수를 읽고 기존 실행 명령을 유지한다. devtools는 프로젝트 명령을 호출하는 앞단의 실행 진입점이다. `package.json`이나 기존 task runner의 명령은 독립적으로 실행할 수 있고, 에이전트는 `devtools.toml`에 정의한 이름 또는 직접 지정한 명령으로 실행한다.

값은 사용자 전역 저장소에서 관리하고 실행 시 환경변수로 주입한다.

## profile과 프로젝트 연결

profile은 프로젝트를 식별하는 사용자 지정 이름이다. `myapp`, `work-api`처럼 지정하며, `local`, `dev`, `staging`은 profile 아래의 env로 구분한다. task 도구도 같은 profile을 프로젝트 식별자로 사용한다.

`var`, `sec`, `env`, `command run`에는 profile이 필요하다. profile은 다음 순서로 선택한다.

1. 명령에 명시한 `--profile`.
2. 현재 위치에서 찾은 `devtools.toml`의 `profile`.
3. 둘 다 없으면 오류.

명시적인 profile은 설정 파일의 profile보다 우선하며, Git 저장소 밖에서도 사용할 수 있다. 값 관리와 직접 명령 실행은 `--profile`만으로 사용할 수 있다. 이름으로 명령을 실행할 때는 명령 정의를 읽을 `devtools.toml`이 함께 필요하다.

```sh
devtools var list --profile myapp
devtools command run --profile myapp --env local -- pnpm dev
```

프로젝트에서 매번 profile을 지정하지 않으려면 다음 설정을 Git으로 추적한다.

```toml
profile = "myapp"
```

파일명은 `devtools.toml`이다. 파일에는 연결 정보와 프로젝트 설정을 두고, secret 값은 넣지 않는다. 설정 형식의 호환성은 도구가 관리하며 사용자는 설정 버전을 작성하지 않는다.

설정은 현재 디렉터리부터 파일시스템 루트까지 올라가며 찾고, 가장 가까운 파일을 사용한다. Git 사용 여부와 저장소 경계는 탐색에 영향을 주지 않는다.

worktree는 체크아웃한 자신의 설정 파일을 사용한다. 저장소 안에 만든 worktree에 설정 파일이 없으면 바깥 저장소의 설정을 사용한다. 프로세스 ID나 `--instance`로 이미 등록된 위치를 선택하면 그 디렉터리의 파일만 읽는다. 파일이 없어졌으면 상위 설정으로 대신하지 않고 오류를 반환한다. 같은 profile을 지정한 worktree나 별도 clone은 전역 저장소의 같은 데이터를 사용한다. profile 식별자는 저장소 경로나 remote URL에서 자동 생성하지 않는다.

## 프로젝트 준비와 명령 탐색

`devtools --help`는 명령을 기능별로 묶어 보여 준다. `cmd`, `var`, `sec` 별칭은
원래 명령 옆에 표시한다. `devtools GROUP --help`로 해당 명령군의 작업 흐름과 옵션을
확인하고, 자동화에 필요한 입력·출력 계약은 `devtools schema GROUP COMMAND`로 조회한다.

```sh
devtools init --profile myapp
devtools project inspect
devtools project inspect --profile myapp
devtools project inspect --dir /path/to/project
devtools schema
devtools version
```

| 명령 | 동작 |
| --- | --- |
| `init [--profile NAME]` | 현재 디렉터리에 `devtools.toml`을 생성한다. 새 설정은 실제 디렉터리 이름을 기본 profile로 사용한다. |
| `project inspect` | 선택된 profile, 설정 출처와 경로, 사용자 전역 경로를 반환한다. |
| `schema` | 짧은 명령 그룹 목록을 JSON으로 반환한다. |
| `schema var get` | 지정한 명령의 입력·출력 스키마를 반환한다. |
| `schema --all` | 전체 카탈로그를 반환한다. 전체 계약 수집이 필요할 때 사용한다. |
| `version` | 빌드 버전과 CLI `protocol_version`을 반환한다. 응답 envelope 버전은 최상위 `schema_version`에 있다. |
| `help`, `--help` | 사람이 읽을 수 있는 짧은 텍스트 도움말을 출력한다. |

`init`은 기존 로컬 설정을 먼저 사용한다. 새 설정에서 `--profile`을 생략하면 실제 디렉터리 이름을 사용하며, 알려진 기존 profile과 겹치면 실제 terminal의 text 출력에서만 공유·다른 이름·취소를 묻는다. JSON, agent, CI, pipe 또는 `--no-interactive`에서는 입력을 읽지 않고 `profile_name_in_use`를 반환한다. `--profile NAME`은 명시적인 선택이므로 추가 조회나 질문 없이 공유할 수 있다. 이름은 자동 변환하거나 숫자를 붙이지 않는다.

기존 설정의 profile과 명시한 이름이 다르거나 설정이 잘못됐으면 파일을 보존하고 오류를 반환한다. 생성 결과는 `data.item`의 `config_path`, `profile`, `profile_source`(`flag/config/directory/prompt`), `profile_presence`(`existing/absent/unchecked`)와 `data.changed`를 반환한다. 세부 분기와 예시는 [init 계약](init-profile-plan.md)을 따른다. Git 스테이징은 수행하지 않는다.

`schema`와 `project inspect`는 조회 명령이다. 전자는 호출 방법을 확인하고, 후자는 현재 프로젝트 연결을 확인하는 데 사용한다.

protocol 12부터 이름 명령의 `run`·`process start`·`project up`은 `serve`에 연결된 proxy
선언을 자동 준비한다. `--proxy`는 비활성 route까지 준비하고 matching route를 요구한다.
`--no-proxy`와 `--proxy=false`는 준비만 생략한다. `run` 옵션은 이름 앞에 둔다.
설정·권한·기존 실행 전환 규칙은 [로컬 네트워크](local-network.md)를 따른다.

인자 없이 실행한 `devtools`도 텍스트 도움말을 제공합니다. `devtools task --help`로
하위 명령을 찾고, `devtools task claim --help`로 사용법을 확인하세요.
에이전트는 `devtools schema task`로 그룹을 탐색한 뒤 `devtools schema task claim`처럼
필요한 명령만 조회할 수 있습니다. 명령별 스키마에는 입력 스키마와 중복되는 옵션
목록을 생략하며, 참조에 필요한 `$defs`는 해당 응답에 함께 제공합니다.

## 공통 값과 env

profile에는 모든 env가 공유하는 공통 값과 env별 값이 있다. env별 값은 공통 값에 키를 추가하거나 같은 키의 값을 덮어쓴다.

| 키 | 공통 값 | local 값 | local의 최종 값 |
| --- | --- | --- | --- |
| `API_TIMEOUT` | `30` | 없음 | `30` |
| `LOG_LEVEL` | `info` | `debug` | `debug` |

값 관리와 직접 명령 실행에서 `--env`는 선택 옵션이다. 생략하면 공통 영역을 대상으로 한다. 이름으로 실행하는 명령은 아래의 `commands` 설정에서 주입 여부와 env를 선택한다.

| 작업 | `--env` 생략 | `--env local` 지정 |
| --- | --- | --- |
| 등록 | 공통 값을 쓴다. | local의 값을 쓴다. |
| 조회 | 공통 값만 조회한다. | 공통 값과 local 값을 합친 최종 상태를 조회한다. |

Linux/macOS의 `env list`, `variable list/get`(`var`), `secret list`(`sec`), `values list`는
잠금 파일이 준비되어 있고 복구가 필요 없는 기존 저장소를 읽기 전용 샌드박스에서
조회할 수 있다. 잠금을 생략하지 않으며 writer와 대기·배제 규칙을 공유한다.
초기화·복구에 쓰기가 필요하면 실패한다. 오류의 `facts.state`와 `value_write` remedy를
확인하고 해당 저장소에 쓰기 가능한 환경에서 조회한 뒤 재시도한다.
다른 조회 명령과 Windows에 같은 지원을 가정하지 않는다.
| 제거 | 공통 값을 제거한다. | local의 값만 제거한다. |
| 직접 명령 실행 | 공통 값을 주입한다. | 공통 값과 local 값을 합쳐 주입한다. |

local의 덮어쓰기 값을 제거하면 공통 값이 다시 적용된다. `unset`은 부모 프로세스의 환경변수를 제거하는 명령이 아니다.

### 조건부 변경과 응답 유실 복구

`variable/secret set/unset`, `env create/remove`, `import`는 선택적으로
`--revision REVISION`으로 조건부 변경을 선택한다. 요청 ID는 생략하면 CLI가 생성하며,
원래 요청의 재시도에는 `--request-id ID`를 지정한다. 먼저 `values revision`
으로 profile 전체의 불투명한 편집 revision을 조회한다. 이 토큰은 값 사용 권한이 아니다.
guard 없는 기존 호출은 기존 입력·출력과 변경 동작을 유지하지만, 호출자가 관측한
과거 상태를 기준으로 한 편집 의도까지 검사하지는 않는다. 모든
writer는 같은 저장소 revision과 commit 경합 검사를 사용한다.

```sh
devtools values revision --profile app
devtools secret set TOKEN --stdin --profile app --revision REVISION --create-only
devtools values request show RETURNED_REQUEST_ID --profile app
```

REVISION은 조회한 revision으로, RETURNED_REQUEST_ID는 변경 응답의 `data.request_id`로 바꾼다.
응답 전체 유실에 대비하려면 실행 전에 명시적 UUID를 보존한다.
성공한 변경과 성공한 no-op은 결과와 요청 식별값을 한 transaction으로 저장한다.
응답이 유실되면 같은 UUID·revision·입력 바이트로 재시도한다. file/stdin의 출처는
identity에 포함하지 않지만 읽은 값과 action·env·모든 변경 옵션은 포함한다.
같은 ID의 다른 입력은 `request_conflict`, 새 요청의 오래된 revision은
`revision_conflict`다. 재시도는 원래 결과를 반환하므로 현재 값은 따로 조회한다.
권한·검증·commit 전 실패는 ID를 소비하지 않는다. 입력을 고칠 때에는 새 UUID를 사용한다.
UUID 문자열은 대소문자까지 동일하게 보존한다. 서로 다른 표기는 별개 요청이며
새 receipt의 저장 경로도 파일시스템의 대소문자 비교에 의존하지 않는다.
기존 receipt는 옮기지 않고 함께 조회한다. 새 protocol 9 변경의 재시도에는
그 계약을 지원하는 실행 파일을 계속 사용한다.

`--create-only`는 guard를 지정한 set에서만 지원하며 선택 계층의 빈 값·만료 값도
기존 값으로 판단해 `value_exists`로 거절한다. 공통 값을 상속하던 env에 새 override를
만드는 것은 허용한다. unset은 해당 계층만 제거하고 kind·ValueID·bundle membership을 유지한다.

`values request show`는 `{profile,item:{request_id,state,result?,created_at,expires_at}}`를
반환한다. state는 `completed` 또는 `expired`이며 만료되면 result를 생략한다.
시각은 UTC RFC3339 문자열이며 기존 시각 없는 receipt는 null과 무기한 재시도를 유지한다.
보호된 root에서는 기존 warm session만 빌리고 daemon 시작·해제·idle 연장을 하지 않는다.
누락은 `request_not_found`/3이며 자동 실행하지 않는다. 새 성공의 replay 기한은 저장부터
30일, `now >= expires_at`부터 `request_expired`/3이다. 메타데이터는 root 수명 동안
보존하므로 만료된 ID도 다시 실행하지 않는다. root 삭제·전체 과거 rollback·다른 root로
profile 이동 이후의 중복 방지는 보장하지 않는다.

guarded import는 CLI의 선택 계층 비교를 유지하며 500,000 bytes·5,000 keys로 제한한다.
bundle import도 500,000 bytes로 제한하며 5,000 keys 제한은 guarded 모드에만 적용한다.
두 모드 모두 dry-run에도 같은 byte 제한을 적용한다. 일반 dotenv와 var/sec의
file/stdin 입력은 raw 128 MiB까지만 읽는다. 따라서 큰 주석을 제거하면 작아지는
dotenv도 raw 입력이 이 상한을 넘으면 거절된다. 초과 입력을 잘라 저장하지 않는다.
파일 크기를 먼저 확인하고 실제 읽기에도 상한을 적용한다. 스트림의 observed는
읽은 하한(limit+1)이며 파일 stat 크기와 구분한다. 취소 시 OS stdin·파일·io.Pipe처럼
닫을 수 있는 입력은 닫아서 읽기를 끝낸다. 임의 blocking non-Closer를 제공하는
embedding host는 해당 읽기를 종료할 책임이 있다. 저장 문서의 기존 합산 한도도 유지한다.
`--dry-run`은 receipt를 만들지 않으므로 같은 UUID로 실제 apply를 할 수 있다. 실제 저장 뒤에는 preview를 포함한 입력 변경에 새 ID가 필요하다.

명령 schema는 정적인 옵션 충돌·동반 필수 조건과 TCP 포트 1..65535를 검증한다.
옵션 규칙은 실행 검사·schema·help에서 같은 조건과 설명을 사용한다. 정적 충돌은
프로젝트·파일·stdin·인증 상태를 조회하기 전에 거절한다. `--proxy`와 `--no-proxy`는
동시 지정할 수 없으며 두 값이 모두 false여도 같다. 반면 두 stdin 소비자의 충돌처럼
활성화 여부를 검사하는 규칙에서는 명시적 false가 입력을 소비하지 않는다.
오류의 `facts.rule_id`와 `facts.options`는 규칙과 참여 옵션을 식별하고 입력 값은 반환하지 않는다.
JSON 입력의 `--file PATH --stdin=false`는 파일만 읽는다. 명시한 빈 파일 경로
`--file=`는 입력 오류다. 내용이 비어 있는 실제 파일이나 빈 값을 등록하는 `--value ""`와는 구분한다.
doctor timeout은 Go duration의 소수·복합 단위와 선행 `+`를 허용한다.
schema의 duration 패턴은 문법만 검사하며, 수치 overflow와 양수 여부는 실행 시
`time.ParseDuration`으로 최종 판정한다. 파일 존재·인증·저장 상태도 실행 시 확인한다.

일반 task cursor의 캐시는 단일 v2 파일에 작은 header, 고정 폭 index와 32-item
JSON chunk를 저장한다. 후속 페이지는 필요한 chunk만 읽고 원래 revision·필터·순서를
유지한다. 공개 `token:offset` 형식과 30분 TTL은 같다. 기존 v1 캐시는 TTL 안에서
계속 읽는다. 이전 실행 파일이 새 캐시를 거절하면 새 조회를 시작한다. graph
캐시 형식은 유지하며 cleanup은 만료 캐시의 raw 파일을 그대로 보관·복원한다.

### secret 자동 생성

`secret generate KEY --revision REVISION`은 명시적으로 초기화·해제한
보호 저장소에 crypto/rand의 32바이트를 padding 없는 base64url 43자로 저장한다.
profile/env 선택은 set과 같고 원문 대신 변경 메타데이터만 반환한다.
기본은 선택 계층의 생성 전용이며, 기존 빈 값·만료 값에도 `value_exists`로 거절한다.
`--replace`는 없는 slot의 생성과 기존 secret 교체를 허용하되 만료 시각을 보존한다.
이미 만료된 slot에는 `value_expired`로 실패한다. variable의 종류를 secret으로 바꾸지 않는다.

응답 유실 뒤 같은 요청을 재시도하면 원래 메타데이터를 반환하고 새 난수를 만들거나
나중 writer의 값을 덮어쓰지 않는다. 실제 commit 전 실패로 사라진 후보는 다음 시도에서
다시 생성할 수 있다. 길이·인코딩·seed 선택이나 값 출력·외부 인증 발급 기능은 제공하지 않는다.

### env 생성과 삭제

env는 값을 등록하거나 실행에 선택하기 전에 명시적으로 생성한다.

```sh
devtools env create local
devtools env create test
devtools env create staging
devtools env list
```

같은 env를 다시 생성하면 `changed: false`로 성공한다. `env list`는 이름을 정렬해 반환한다. env 이름에는 profile과 같은 문자 규칙을 적용한다. profile의 첫 값 등록이나 env 생성 시 전역 데이터가 준비된다.

존재하는 env를 지정해야 값 등록·조회·제거와 환경변수 주입을 수행할 수 있다. 없는 env를 지정하면 오류를 반환한다. 이름 명령의 설정에서 선택한 env에도 같은 규칙을 적용한다.

env를 삭제하려면 해당 env에 직접 설정한 var와 sec 값을 먼저 제거한다. 공통 영역에서 상속되는 값은 유지한다.

```sh
devtools var unset LOG_LEVEL --env local
devtools sec unset DATABASE_URL --env local
devtools env remove local
```

해당 env에 직접 설정한 값이 남아 있으면 삭제 요청은 오류를 반환한다. `env create`와 `env remove`도 `--profile NAME`으로 대상 profile을 지정할 수 있다.

## 일반 변수: variable / var

`variable`은 정식 이름이고 `var`는 같은 동작을 하는 별칭이다. 일반 변수는 값을 읽을 수 있다.

```sh
# 공통 값 등록
devtools var set LOG_LEVEL --value info

# local에서 덮어쓰기
devtools var set LOG_LEVEL --env local --value debug

# 파일 전체를 값 하나로 등록 (실제 값이 담긴 일반 파일 준비)
devtools var set API_URL --file /path/to/api-url

# POSIX 셸에서 파이프 입력: 끝 개행 없이 전달
printf '%s' 'https://example.com' | devtools var set API_URL --stdin

# 공통 값 조회: info
devtools var get LOG_LEVEL

# local의 최종 값 조회: debug
devtools var get LOG_LEVEL --env local

# 공통 키 목록과 local의 최종 키 목록
devtools var list
devtools var list --env local

# local 덮어쓰기 제거: 이후 local에서도 공통 값 적용
devtools var unset LOG_LEVEL --env local

# 공통 값 제거
devtools var unset LOG_LEVEL
```

기본 목록은 값 대신 키와 출처를 보여준다. 값을 읽으려면 `get`을 사용한다. 위 명령들은 모두 `--profile NAME`으로 프로젝트 연결을 대신할 수 있다.

`set`은 `--value`, `--file`, `--stdin` 중 정확히 하나를 받는다. `--file`은 일반 파일
전체를 값 하나로 읽으며 dotenv 구문을 해석하지 않는다. `--stdin`은 파이프나 파일
리다이렉션을 받으며 터미널 입력을 받지 않는다. 파일과 stdin은 공백·CRLF·마지막 개행을
그대로 보존한다. `--value ""`, 빈 파일, 빈 stdin은 모두 빈 값을 등록한다.
입력 경로와 무관하게 var로 저장되며 sec로 분류되지 않는다. 설치본의 지원 여부는
`devtools schema var set`에서 확인한다.

키는 영문자 또는 밑줄로 시작하고, 이후에는 영문자·숫자·밑줄을 사용한다. 값은 UTF-8 문자열이며 빈 문자열도 명시적인 값으로 취급한다. 환경변수로 전달할 수 있도록 NUL 바이트는 오류로 처리한다. 값의 `$NAME` 같은 문자열은 입력한 그대로 저장한다.

같은 값을 다시 등록하거나 이미 비어 있는 영역의 값을 제거하면 `changed: false`로 성공한다. 키 종류는 값을 모두 제거한 뒤에도 유지된다.

`--revision`과 `--request-id`를 쓰는 재시도는 입력 경로 대신 읽은 값으로 동일성을
판단한다. 같은 요청의 `--value`를 파일이나 stdin으로 바꿔도 값이 같으면 replay되며,
끝 개행을 포함해 값이 달라지면 `request_conflict`를 반환한다.

## 민감한 변수: secret / sec

`secret`은 정식 이름이고 `sec`는 같은 동작을 하는 별칭이다. secret은 프로세스에 주입할 수 있지만, 값을 반환하는 조회 명령은 제공하지 않는다.

먼저 [vault 설정](secret-protection.md)을 완료하고 잠긴 키 세션을 해제한다.
해제된 세션은 재사용하므로 명령마다 암호를 입력하지 않는다.

값 등록은 파일이나 stdin을 사용한다. 다음 파일 경로는 실제 값을 담은 파일을 준비한 뒤 사용한다.

`--file`은 일반 파일을 읽고, `--stdin`은 파이프나 파일 리다이렉션으로 전달된 데이터를 읽는다. 한 번의 호출에서 입력 방식 하나를 선택한다. 공백과 마지막 개행을 포함해 입력 내용을 그대로 저장하므로 입력 파일은 사용할 값과 정확히 일치하게 준비한다.

```sh
# 공통 secret 등록
devtools sec set API_TOKEN --file /path/to/token

# local secret 등록: 셸은 파일 내용을 명령 인자로 펼치지 않음
devtools sec set DATABASE_URL --env local --stdin < /path/to/database-url

# 값 없이 키와 출처 확인
devtools sec list
devtools sec list --env local

# 지정한 영역의 값 제거
devtools sec unset DATABASE_URL --env local
devtools sec unset API_TOKEN
```

secret에는 값을 명령 인자로 넘기는 `--value`를 제공하지 않는다.
수동 잠금이나 암호 세션 만료 뒤에는 명시 해제가 필요하다. 파일·stdin 입력은 secret 값을 에이전트가 직접 읽거나 명령 문자열에 포함할 필요 없이 등록하는 경로다.

키의 종류는 profile 단위로 고정한다. 같은 키를 어떤 env에서는 var, 다른 env에서는 sec로 취급하지 않는다. env는 값만 덮어쓴다.

## 변수와 secret 함께 보기: values list

`var list`와 `sec list`는 한 종류씩 보여준다. `values list`는 env에 어떤 값이 있는지
두 종류를 한 목록으로 보여준다.

```sh
# 공통 variable과 secret
devtools values list

# local에서 실제로 쓰는 값: 공통 값과 local 값을 합친 최종 상태
devtools values list --env local
```

```text
Kind      Key ↑         Source  Overrides
secret    API_TOKEN     common  No
secret    DATABASE_URL  env     No
variable  LOG_LEVEL     env     Yes
```

`Source`는 값이 있는 영역이다. `common`은 공통 값, `env`는 선택한 env의 값이며 `Overrides`는
그 값이 공통 값을 덮어쓰는지를 나타낸다. 값은 variable도 보여주지 않으므로 필요하면
`var get`으로 읽는다. vault가 잠겨 있어도 조회할 수 있다. 값 하나를 등록하거나 제거할 때는
`var`와 `sec`를 사용한다.

## 기존 dotenv 파일 가져오기: import

var와 sec가 섞인 `.env` 파일을 한 번에 가져온다. 에이전트는 파일 경로와 공개할 키 이름을 전달한다.

```sh
# 값 없이 키별 분류와 변경·충돌 여부 확인
devtools import --file .env.local --env local --dry-run

# 새 키 중 공개할 키를 반복 지정
devtools import --file .env.local --env local --var NODE_ENV --var LOG_LEVEL --var PORT

# 기존 값 교체를 포함해 가져오기
devtools import --file .env.local --env local --overwrite

# 프로젝트 연결 대신 profile 지정, 공통 영역에 등록
devtools import --file .env --profile myapp
```

기존 키는 profile에 등록된 var/sec 종류를 유지한다. 새 키 중 `--var KEY`로 지정한 키는 var, 나머지는 sec가 된다. `--var`로 지정한 키는 입력 파일에 있어야 한다. 기존 sec를 `--var`로 지정하면 종류 충돌로 처리한다. 종류는 값을 모두 제거한 키에도 유지된다.

`--env`를 생략하면 공통 영역, 지정하면 이미 존재하는 해당 env에 등록한다. 비교 대상은 선택한 영역에 직접 저장된 값이다. 공통 값을 상속하던 env에 값을 등록하면 새 덮어쓰기 항목이 된다.

같은 값은 `unchanged`로 성공한다. 기존 값이 다르면 `conflict`가 되고, `--overwrite`를 지정하면 `update`로 처리한다. 입력 전체를 검증하고 저장 잠금 안에서 최신 상태와 비교한 뒤 한 번에 저장한다. 문법 오류나 충돌이 있으면 기존 값 전체를 유지한다. 원본 파일은 가져오기 후에도 유지된다.

`--dry-run`은 저장소를 수정하지 않고 현재 상태를 미리 확인한다. 성공 응답의 `items`는 키 이름순이며 각 항목은 `key`, `kind`, `action`을 가진다. `action`은 `add`, `update`, `unchanged`, `conflict`, `kind_conflict` 중 하나다. 결과에는 값 대신 메타데이터만 포함한다.

```json
{"schema_version":1,"ok":true,"data":{"profile":"myapp","env":"local","dry_run":true,"changed":false,"applicable":true,"items":[{"key":"PORT","kind":"variable","action":"add"},{"key":"TOKEN","kind":"secret","action":"add"}]}}
```

`changed`는 실제 저장 변경 여부이고, 미리보기에서는 항상 false다. `applicable`은 현재 옵션으로 전체를 적용할 수 있는지 나타낸다. 미리보기는 충돌이 있어도 종료 코드 0과 `applicable: false`를 반환한다. 실제 적용에서 충돌하면 `import_conflict`와 종료 코드 3을 반환하고 `error.details.facts.import_items`에 충돌한 key/kind/action을 제공한다. 미리보기와 실제 적용 사이의 변경은 실제 적용 시 다시 검사한다.

입력은 UTF-8 일반 파일이다. 지원 문법은 다음과 같다.

- `KEY=value`, 선택적인 `export` 접두사, 빈 값, 빈 줄, `#` 주석.
- CRLF 개행과 파일 처음의 UTF-8 BOM.
- 따옴표 없는 값은 양끝 공백을 정리한다. `#`가 값의 처음이거나 공백·탭 뒤에 있으면 주석으로 해석한다. `a#b`는 그대로 저장한다.
- 작은따옴표 안의 값은 리터럴로 저장한다. 큰따옴표 안에서는 `\n`, `\r`, `\t`, `\"`, `\\`, `\$`를 해석하고 나머지 백슬래시 조합은 그대로 보존한다.
- 따옴표로 감싼 여러 줄 값은 개행을 포함해 저장한다. 닫는 따옴표 뒤에는 공백과 주석을 허용한다.
- `$NAME`, `${NAME}`, `$(...)`는 문자열로 저장한다. 파일은 셸 명령으로 실행하지 않는다.

중복 키·잘못된 키·닫히지 않은 따옴표·NUL·잘못된 UTF-8은 `invalid_dotenv`와 종료 코드 2로 처리한다. 문법 오류에는 `error.details.sources`의 dotenv source에 확인된 행과 고정된 원인 설명을 제공한다. column은 아는 경우만 제공한다. 파일 내용과 값은 진단에 포함하지 않는다.

## 재사용할 값 묶음: bundle

profile/env 전체 선택이 기본이다. frontend·backend·deploy처럼 일부 값만 반복해서
사용할 때 bundle에 var/sec 키를 한 번 등록하고 실행마다 그 이름을 선택한다.
같은 ValueID를 공유하므로 값을 복사하거나 명령마다 키 목록을 입력하지 않는다.
먼저 `bundle list`에서 현재 `revision`을 조회한다. 기존 `API_URL`과 `TOKEN`,
이미 만든 `local` env와 설치된 명령을 사용하는 예시다. `REVISION`은
조회한 revision으로, `my-installed-command`는 사용할 프로그램으로 바꾼다.

```sh
devtools bundle list
devtools bundle set backend --key API_URL --key TOKEN --revision REVISION
devtools values inspect --bundle backend --env local
devtools run --bundle backend --env local -- my-installed-command
```

반복해서 사용하는 선택은 프로젝트의 명령 설정에 저장할 수 있다.
아래 설정을 기존 `devtools.toml`에 추가하면 이후에는 `devtools run api`만 실행한다.
`my-installed-command`는 앞 예시와 같은 설치된 프로그램이다.

```toml
[commands.api]
exec = ["my-installed-command"]
inject = true
env = "local"
bundle = "backend"
```

선택 우선순위는 CLI `--bundle` → command `bundle` → project `bundle` → `all`이다.
env는 선택한 값의 슬롯을 정한다. `none`은 profile 값을 선택하지 않으며 `--env`만으로
해제되지 않는다. `--bundle`만으로 `inject = false`인 이름 명령의 주입을 활성화하지는 않는다.
주입하려면 `inject = true` 또는 명시 `--env`가 필요하다. 부모 환경 상속은 별도이므로
부모에 있던 credential까지 제거하지 않는다.
없는 bundle과 선택 밖 var binding은 오류다. 자동으로 전체 선택으로 바꾸지 않는다.

`bundle set`은 전체 membership을 원자적으로 교체한다. `rename`은 ID를 유지하고
`remove`는 묶음만 제거한다. `import --bundle NAME`은 가져온 키를 같은 transaction에서
묶음에 추가하며 기존 kind/overwrite 규칙을 유지한다. 멤버 변경은 이후 실행에 적용하고
이미 전달한 값을 회수하지 않는다. 수정 충돌은 최신 revision을 조회해 새 요청으로 처리한다.
암호화 profile 전송은 bundle ID와 공유 ValueID membership을 보존하면서 대상 기기의
profile ID·저장 세대·keyset을 새로 만든다. bundle은 동일 사용자 앱의 권한 경계가 아니다.

## 값 메타데이터와 사용처: values

`values inspect --profile NAME [--env ENV] [--bundle all|none|NAME]`은 선택한
입력의 이름·종류·common/env 출처·ID·논리 버전·저장소 세대를 조회한다.
원문과 launch/session 권한은 반환하지 않는다. 키를 새로 해제하거나 세션 수명을
연장하지 않으며, 보호된 저장소가 잠겨 있으면 `verification_pending`을 반환한다.
보호 없는 공개 전용 저장소는 키 없이 조회한다. `unsealed` profile의 값 manifest는
`integrity_verified: false`로 구분한다. 보호된 루트 안에서도 이 값은 false이며,
그 루트의 인증 요구는 별도로 유지한다. 조회 중 legacy 데이터를 이행하거나 OS 인증 창을 띄우지 않는다.

`values uses --dir PATH`는 해당 프로젝트의 설정상 선택(`kind: declared`)과
보존된 실행의 전달 기록(`kind: delivered`)을 구분한다. 실행 전에 준비한 기록은
`prepared`이며 전달이 확인된 기록으로 취급하지 않는다. 명령마다 키를 열거할
필요는 없다. 선언에는 output 정책, 실제 전달 기록에는 적용된 stdout/stderr 모드가
포함된다. 앱이 어떤 값을 읽었는지, 외부 인증에 성공했는지는 관찰하지 않는다.

`command list/inspect`의 `item.selection` 또는 `items[].selection`은 command →
project → all 순서로 정한 선택이다. `command inspect`는 최상위 `values`에 현재
입력을 덧붙인다. `process status`도 최상위 `values`를 반환한다. `process list`는
선택한 페이지의 안전한 요약만 반환하며 과거 실행의 값 payload를 열지 않는다.
값 상태는 `process status`에서 확인한다. record의
`input_version`은 실제 준비한 payload의 안전한 메타데이터이며 이전 실행에는
없을 수 있다. 과거 실행의 `selection`과 현재 `values.current.spec.selection`은
다를 수 있다. 현재 선택에는 실행 때 명시한 bundle/env override를 계속 적용한다.

비교 상태는 `current`(같은 유효 입력), `pending`(변경 대기), `failed`(만료·누락·
무결성 오류 등), `verification_pending`(잠금 등으로 확인 대기), `unknown`이다.
전달 기록이나 현재 입력을 비교할 수 없으면 변경 없음으로 추측하지 않는다.
`inspect`와 설정 선언은 비교 대상 실행이 없어 `unknown`과
`inspection_only`/`declared_only` 이유를 사용하며, 조회한 입력은 `current` 필드에
별도로 제공한다. 조회 요청이 정상 처리되면 종료 코드 0이며 위 상태는 본문에서
확인한다. 프로젝트 조회 자체의 실패 등은 기존 JSON 오류로 반환한다.

유효 입력은 실제 전달 슬롯의 출처·ID·버전과 profile/storage 세대로 비교한다.
같은 값 재저장, 암호화 키 epoch 변경, 선택 밖 슬롯 변경은 변경 대기를 만들지
않는다. 새 bundle 멤버·유효 override·복원된 저장소 세대는 입력을 바꾼다.
기본 동작은 변경 상태 표시이며 기존 앱을 재시작하지 않는다.

### 외부 공급자에서 값 받기: values pull

값은 vault에서 관리하고, 필요할 때 Infisical 같은 외부 공급자에서 받아 온다.
공급자에는 이 명령을 실행할 때만 접속한다. `command run`과 프로세스 시작은 vault의
값만 쓰므로 공급자가 느리거나 끊겨도 달라지지 않는다.

```sh
# 처음 한 번: 받을 프로젝트와 환경을 정해 공통 값에 연결
devtools values pull infisical --remote-project shop-1a2b --remote-env dev

# 이후: 연결된 공급자가 하나면 이름도 생략
devtools values pull

# 저장하기 전에 바뀔 키와 충돌 확인
devtools values pull --dry-run

# 양쪽 값이 다른 키를 공급자의 값으로 교체
devtools values pull --key API_TOKEN --overwrite
```

Infisical은 공식 `infisical` CLI 0.46.4 이상을 사용하며 `infisical login`으로 한 로그인을
그대로 쓴다. devtools는 토큰이나 Client Secret을 받거나 저장하지 않는다. 부모 환경의
`INFISICAL_TOKEN`은 전달하지 않는다. 개인 override 값은 받지 않고, 다른 키를 참조하는
값은 풀어낸 결과를 받는다.

연결(서버, 프로젝트, 환경, 폴더)은 이 PC의 profile과 `--env`마다 하나씩 vault와 함께
저장한다. `devtools.toml`은 바꾸지 않으며 백업과 profile 전송에도 포함하지 않는다. `--env`는
devtools env를, `--remote-env`는 공급자의 환경을 고른다. 연결된 뒤에 다른 위치를 지정하면
`provider_link_conflict`로 멈춘다. 위치를 바꾸려면 `values unlink`를 먼저 실행한다.

사람이 터미널에서 실행하면 처음에 필요한 것을 차례로 묻는다. 로그인하지 않았으면
`infisical login`을 이어서 실행하고, 지정하지 않은 프로젝트와 환경은 목록에서 고르게 한다.
push에서는 목록에서 새 프로젝트도 만들 수 있다. 고르지 않고 나가면 종료 코드 130으로 끝나며
아무것도 저장하지 않는다. 이미 만든 프로젝트는 공급자에 남는다. JSON 출력, 파이프, agent와
CI에서는 묻지 않고 `provider_login_required`나 `provider_not_linked`로 필요한 명령을 알린다.

마지막으로 맞춘 값과 비교해 바뀐 쪽을 정한다.

| `state` | 뜻 | 옵션 없는 pull |
| --- | --- | --- |
| `remote_only` | 공급자에만 있음 | `add` |
| `remote_changed` | 공급자에서만 바뀜 | `update` |
| `in_sync` | 양쪽이 같음 | `unchanged` |
| `vault_changed` | vault에서만 바뀜 | `unchanged` |
| `conflict` | 양쪽이 서로 다르게 바뀜 | 전체를 멈춤 |
| `same_name` | 이름만 같고 공유한 적 없음 | `unchanged` |
| `vault_only` | vault에만 있음 | `unchanged` |
| `remote_deleted` | 공유하던 키가 공급자에서 사라짐 | `unchanged` |
| `vault_deleted` | 공유하던 키를 vault에서 지움 | `unchanged` |

`--key`나 `--all`로 고른 키는 이후에도 공유한다. 고른 키의 값이 서로 다르면 `--overwrite`가
있어야 vault 값을 바꾼다. 충돌하는 키가 하나라도 있으면 아무것도 저장하지 않고
`sync_conflict`로 끝난다. 삭제는 자동으로 옮기지 않는다. 저장할 수 없는 키는 건너뛰고
`action`을 `skip`으로 알린다. `reason`은 환경변수 이름으로 쓸 수 없는 `invalid_name`,
값에 NUL이 있는 `invalid_value`, 계정이 값을 볼 수 없는 `value_hidden`이다.

새 키는 secret으로 저장한다. `--var KEY`로 지정했거나 현재 프로젝트가 `vars`로 요구하는 키는
variable로 저장하며, 이미 있는 키의 종류는 바꾸지 않는다. 값과 연결은 한 번에 저장하므로
실패하면 둘 다 이전 상태로 남는다. 같은 profile의 pull과 push는 한 번에 하나씩 실행한다.
공급자를 읽는 동안에도 다른 명령은 vault를 쓸 수 있으며, 그사이 vault가 바뀌면 새 상태로 다시
판단한다. 오프라인일 때 `infisical`이 돌려주는 예전 값은 쓰지 않는다.

켜진 서버는 다른 값 변경과 똑같이 `values_update` 설정을 따른다.

### 외부 공급자로 값 보내기: values push

vault의 값을 연결된 공급자에 올린다. 연결, 로그인, `state`와 기준 값은 `values pull`과 같다.

```sh
# 처음 한 번: 올릴 곳과 공유할 키 지정
devtools values push infisical --remote-project shop-1a2b --remote-env dev --key API_TOKEN

# 이후: 공유하는 키 중 vault에서 바뀐 것만 올림
devtools values push

# 모든 키를 공유하기 전에 확인
devtools values push --all --dry-run

# vault에서 지운 키를 공급자에서도 삭제
devtools values push --delete OLD_KEY
```

옵션 없는 push는 `vault_changed`인 키만 `update`한다. `vault_only`와 `same_name`은 공유한 적이
없으므로 `--key`나 `--all`로 골라야 올린다. 고른 키를 공유한 적이 없는데 값이 다르거나, 공유한
뒤 공급자에서 바뀌었으면 `--overwrite`가 있어야 바꾼다. 이런 키가 하나라도 있으면 아무것도
보내지 않고 `sync_conflict`로 끝난다.

`--env`로 고른 env에서는 그 env에 직접 저장한 값만 올린다. 공통 값을 물려받는 키는 `--all`에
들어가지 않으며, `--key`로 고르면 `key_not_found`(`reason: "inherited"`)로 끝나고 공통 값을
올리는 명령을 안내한다.

삭제는 `--delete KEY`로만 옮긴다. 공유하던 키를 vault에서 먼저 지워야 하며, 마지막으로 맞춘 뒤
공급자의 값이 바뀌었으면 `--overwrite`가 필요하다. Infisical에서 공유 값을 지우면 그 키에 둔
개인 override도 함께 사라진다.

공급자가 그대로 보관하지 못하거나 원래 자리를 덮어쓰는 값은 보내지 않는다.

| `reason` | 올리지 않는 값 |
| --- | --- |
| `empty_value` | 빈 값 |
| `outer_whitespace` | 앞뒤에 공백이나 줄바꿈이 있음; 마지막 줄바꿈 하나는 허용 |
| `reference` | `${...}`가 있어 공급자가 다른 값으로 바꿈 |
| `remote_reference` | 공급자의 값이 다른 키를 참조함 |
| `imported` | 공급자가 다른 위치에서 가져온 값 |
| `expired` | vault에서 만료됨 |

`--key`로 골랐거나 이미 공유하는 키에 이런 값이 있으면 아무것도 보내지 않고
`value_not_supported`로 끝난다. `--all`로 함께 고른, 공유한 적 없는 키는 `skip`으로 알리고
나머지를 올린다. 계정이 공급자의 값을 볼 수 없는 키도 `value_hidden`으로 건너뛴다.
종류(secret·variable)와 만료 시각은 보내지 않는다.

키는 20개씩 보내고, 끝나면 공급자를 다시 읽어 값이 그대로 저장됐는지 확인한다. 중간에 실패하면
`push_incomplete`가 올라간 키와 남은 키를 `facts.outcomes`에 `pushed`·`not_pushed`로 나누며, 같은
명령을 다시 실행하면 남은 키만 올린다. 결과를 확인하지 못한 키가 있으면 `push_outcome_unknown`에서
`unknown`으로 알린다. 도중에 취소해도 이미 올라간 키는 맞춘 것으로 기록한다.

Infisical Cloud는 1분에 처리하는 요청 수를 제한한다. pull과 push는 이 한도에 걸리면 서버가 알려준
시간(최대 1분)만큼 기다렸다가 이어서 실행하므로, 키가 많아도 명령을 한 번만 실행하면 된다. 1분에
100여 개를 올린다. 기다리는 동안 다른 사람이 아직 보내지 않은 키를 바꿨으면 덮어쓰지 않고
`push_incomplete`로 멈춘다. 연달아 두 번 기다려도 진행되지 않으면 `rate_limited`로 끝난다.

값은 명령 인자나 디스크의 파일에 남기지 않고 `infisical` 프로세스만 읽을 수 있는 통로로 넘긴다.

### 연결 확인과 해제: values status, values unlink

```sh
# 연결된 위치와 마지막으로 맞춘 뒤 vault에서 바뀐 키
devtools values status

# 한 키만 더는 공유하지 않기
devtools values unlink --key API_TOKEN

# 이 env의 연결 지우기
devtools values unlink
```

두 명령은 공급자에 접속하지 않는다. `values status`는 연결된 모든 env를 보여 주며 `--env`나
공급자 이름으로 좁힌다. 키의 `state`는 마지막으로 맞춘 값과 비교한 결과라 `unchanged`,
`vault_changed`, `vault_deleted`, `vault_only` 중 하나다. 공급자에서 바뀐 키는 `values pull --dry-run`으로
확인한다. vault가 잠겨 있으면 연결과 공유하는 키 이름만 보여 주고 `state`는 `unknown`,
`complete`는 `false`가 된다.

`values unlink`는 연결과 마지막으로 맞춘 기록만 지운다. vault와 공급자의 값은 그대로 남는다.
`--key`로 공유를 멈춘 키는 다시 고를 때까지 push와 pull이 바꾸지 않는다. 다만 vault에서 이미
지운 키는 `--key`로 해제할 수 없다. 기록이 없으면 옵션 없는 pull이 공급자에만 있는 새 키로
보고 다시 받기 때문이다. 이런 키는 `values push --delete`로 공급자에서도 지우거나
`values pull --key`로 되살린다.

연결 기록 파일이 손상되거나 바뀌면 네 명령이 모두 `invalid_storage`(`reason: "links_unreadable"`)로
멈춘다. vault의 값과 다른 명령은 그대로 쓸 수 있다. 이때 `--key` 없는 `values unlink`는 기록
전체를 지우므로 모든 env의 연결이 풀린다. 그다음 pull이나 push로 다시 연결한다.

## 프로젝트 명령: command

`command`는 `devtools.toml`에 등록된 명령을 조회·확인·실행한다. `command list`는 이름과 `exec`, `inject`, `env`, `serve`, `selection`, `output`, `values_update` 요약을 이름순으로 반환하고, `command inspect NAME`은 해당 명령의 `bind`, project와 command 요구 사항을 합친 `requirements`, readiness 설정까지 보여준다. 다른 프로젝트를 조회할 때는 두 조회 명령에 `--dir PATH`를 지정할 수 있다.

```sh
devtools command list
devtools command inspect dev
devtools command list --dir ../other-project
```

`devtools run`과 `devtools command run`, `devtools cmd run`은 같은 명령이다.
환경변수 주입을 선택하면 var와 sec를 함께 적용한다.

### 직접 명령 실행

`--` 뒤에 실행 파일과 인자를 지정한다. 실행 위치는 devtools를 호출한 현재 디렉터리다.

```sh
# 공통 값만 주입
devtools command run -- pnpm dev

# 공통 값에 local 값을 덮어써 주입
devtools command run --env local -- pnpm dev

# devtools.toml 없이 실행
devtools command run --profile myapp --env local -- pnpm dev
```

### 이름으로 명령 실행

`devtools.toml`의 `commands`에 명령별 실행 내용과 환경변수 주입 설정을 둔다.

```toml
profile = "myapp"

[commands.dev]
exec = ["pnpm", "dev"]
inject = true
env = "local"

[commands.check]
exec = ["pnpm", "check"]
inject = true
env = "test"

[commands.lint]
exec = ["pnpm", "lint"]
```

```sh
devtools command run dev
devtools command run check
devtools command run lint
```

`exec` 배열의 첫 항목은 실행 파일이고, 나머지는 해당 프로그램에 전달할 인자다. 각 이름은 단일 명령을 실행한다.
새 실행은 기본적으로 non-TTY stdout/stderr를 보호한다. `output`, `stdout`, `stderr` 설정과
명시 raw 예외는 [실행 출력 보호](output-protection.md)를 참고한다.

devtools 0.22.2 이상에서 명령 이름은 1~128자로, `:`·`/`·`@` 같은 특수문자와 공백·한글을 사용할 수 있다.
첫 글자 `-`와 제어문자(NUL, 줄바꿈, 탭 등)는 허용하지 않는다.
이름은 입력한 문자열 그대로 조회하며 정규식이나 namespace로 해석하지 않는다.
TOML에서는 특수문자가 포함된 key를 큰따옴표(`"`)나 작은따옴표(`'`)로 감싼다.
셸에서는 공백이나 셸 문법 문자가 포함된 이름을 따옴표로 감싸거나 escape한다.

```toml
[commands."dev:docs"]
exec = ["pnpm", "run", "docs:dev"]

[commands.'문서 개발']
exec = ["pnpm", "run", "docs:dev"]
```

```sh
devtools run dev:docs
devtools run '문서 개발'
```

`dev:docs`는 devtools가 조회하는 명령 이름이고, `docs:dev`는 `pnpm run`에 전달하는
프로젝트 스크립트 이름이다. 두 이름은 같을 필요가 없다. profile·env·port·proxy 이름은
명령 이름과 별도의 규칙을 사용한다.

에이전트나 CLI가 콜론을 거부하면 `devtools version`과 `devtools schema command run`으로
실제로 실행되는 설치본을 확인한다. 최신 릴리즈를 게시해도 설치된 CLI와 Agent Skill은
각각 업데이트해야 한다. [Agent Skill 업데이트](agent-skill.md#업데이트)를 참고한다.

| 설정 | 동작 |
| --- | --- |
| `inject = false` 또는 생략 | 부모 프로세스의 환경을 상속한다. |
| `inject = true`, `env` 생략 | 부모 환경에 profile 공통 값을 주입한다. |
| `inject = true`, `env` 지정 | 부모 환경에 공통 값과 해당 env 값을 합쳐 주입한다. |

이름 명령은 선택된 `devtools.toml`이 있는 디렉터리에서 실행한다. 프로젝트 하위 폴더에서 `devtools command run dev`를 호출해도 같은 실행 위치를 사용한다. worktree에서는 해당 worktree의 설정 파일과 실행 위치를 사용한다.

`[remote]`를 설정하면 같은 명령을 다른 컴퓨터에서 실행하고 바뀐 파일을 가져올 수 있다.
`run --on NAME`은 이번 실행의 위치를 정한다. [다른 컴퓨터에서 명령 실행하기](remote.md)를 따른다.

### 이름 명령의 env 선택

실행 시 `--env`를 지정하면 명령 설정의 env보다 우선하며, 환경변수 주입을 활성화한다.

```sh
# commands.dev에 설정된 local 사용
devtools command run dev

# staging으로 덮어써 실행
devtools command run --env staging dev

# 주입 설정을 생략한 lint에도 local 값 주입
devtools command run --env local lint
```

명시적인 `--env`는 `inject = false`로 설정된 명령에서도 주입을 활성화한다. `--env`를 생략하면 명령의 `inject`와 `env` 설정을 적용한다.

### 이름 명령에 추가 인자 전달

추가 인자는 `exec` 배열 끝에 순서대로 붙는다. devtools 옵션인 `--profile`, `--env`는
명령 이름 앞에 두면 protocol v5와 v6에서 모두 사용할 수 있다.

```toml
[commands.test]
exec = ["pnpm", "test"]
inject = true
env = "test"
```

```sh
# pnpm test --watch 실행
devtools run test -- --watch

# staging 값을 주입하고 pnpm test --watch 실행
devtools run --env staging test -- --watch

# 실행 프로그램의 도움말 보기
devtools run test -- --help

# devtools run의 도움말 보기
devtools run --help
```

이 `NAME -- ARG...` 형식은 v0.22.3과 v0.23.0 이상에서 모두 지원한다.
공백을 포함한 인자도 입력한 경계를 유지해 전달한다. `exec`에 셸을 지정했다면
추가 인자의 의미는 해당 셸의 호출 규칙을 따른다.

v0.23.0부터 적용되는 CLI protocol v6에서는 `--`를 생략할 수 있다.
명령 이름 앞에서만 devtools 옵션을 해석하고, 이름 뒤의 인자는 모두 실행 프로그램에
전달한다. 이 규칙은 `run`, `command run`, `cmd run`에만 적용한다.

```sh
# v0.23.0 이상에서 구분자 없이 실행
devtools run --env staging test --watch

# 실행 프로그램에 --help 전달
devtools run test --help
```

| 호출 형식 | 실행 프로그램에 전달하는 인자 |
| --- | --- |
| `devtools command run -- PROGRAM ARG...` | 직접 실행할 프로그램과 인자 |
| `devtools command run NAME -- ARG...` | 등록된 `exec` 뒤에 추가할 인자; protocol v5와 v6에서 지원 |
| `devtools command run NAME ARG...` | 등록된 `exec` 뒤에 추가할 인자; v0.23.0의 protocol v6부터 지원 |

protocol v6에서도 명령 이름 바로 뒤의 `--` 하나는 구분자로 처리한다. 이후의 `--`는
실행 프로그램에 그대로 전달한다. 첫 인자로 `--`를 넘기려면
`devtools run NAME -- -- ARG...`로 쓴다. 직접 프로그램을 실행하는 형식에는
계속 `--`가 필요하다.

protocol v6의 `devtools run test --env staging`은 실행 프로그램에 `--env staging`을
전달한다. devtools의 환경을 선택하려면 `devtools run --env staging test`로 쓴다.
설치한 빌드의 버전과 입력 계약은 `devtools version`, `devtools schema command run`으로
확인한다. 다른 명령의 옵션 위치는 바뀌지 않는다.

### 여러 단계 구성

여러 단계의 순서와 실패 처리는 프로젝트의 task runner 또는 명시적으로 실행한 셸이 담당한다. devtools는 그 진입 명령을 실행하고, 선택한 환경을 자식 프로세스에 전달한다.

예를 들어 위의 `commands.check`는 다음 프로젝트 스크립트를 호출할 수 있다.

```json
{
  "scripts": {
    "check": "pnpm lint && pnpm test"
  }
}
```

셸에서 단계를 구성할 때는 실행할 셸과 명령 문자열을 명시한다.

```toml
[commands.check]
exec = ["sh", "-c", "go vet ./... && go test ./..."]
inject = true
env = "test"
```

이 POSIX 셸 예시에서는 앞 명령이 성공해야 다음 명령을 실행한다. 선택한 환경변수는 두 명령에 상속된다.
Windows에서는 설치한 task runner나 명시 PowerShell 검사 스크립트로 같은 순서를 구성한다.

### 환경변수와 프로세스 동작

주입을 선택한 실행의 환경변수 우선순위는 다음과 같다. 오른쪽 값이 같은 키의 왼쪽 값을 덮어쓴다.

```text
부모 프로세스 환경 → profile 공통 값 → 선택한 env 값
```

주입은 실행한 자식 프로세스와 그 자식에만 적용된다. 에이전트의 부모 셸이나 다른 터미널의 환경변수는 바뀌지 않는다. 같은 profile을 공유해도 각 worktree는 실행할 때 env를 따로 선택할 수 있다.

`command run`은 자식 프로세스의 신호와 종료 코드를 보존하고 출력을 JSON으로 감싸지 않는다.
새 실행은 non-TTY stdout·stderr에서 실제 전달 secret을 기본 마스킹한다.
공개 var는 마스킹 패턴이 아니다. 짧은 secret도 마스킹하므로 정상 출력 일부가 가려질 수 있다.
TTY·바이너리 예외와 한도는 [출력 보호](output-protection.md)를 따른다.

실행 파일은 선택한 실행 디렉터리와 최종 환경의 PATH를 기준으로 찾는다.
Unix에서는 `SIGINT`, `SIGTERM`, `SIGHUP`을 자식 프로세스 그룹에 전달하고 3초 후 남은
프로세스를 정리한다. 신호 종료 코드는 `128 + 신호 번호`다. Windows에서는 소유 Job의
CTRL_BREAK·종료 경계를 사용한다. batch 인수 제한과 PowerShell 5.1의 인수 전달 한계는
[Windows 실행 안내](windows.md#storage-and-processes), WSL의 명시 `.exe` 실행은
[WSL 안내](wsl.md#projects-and-storage)를 따른다.

## 출력과 비대화형 사용

`devtools doctor [COMMAND]`로 프로젝트 환경과 필수 조건을 진단한다.
설정의 requirements와 실행 전 검사는 [개발환경 진단](doctor.md)을 따른다.

조회·변경 명령은 항상 JSON을 반환한다. 성공은 stdout, Devtools 오류는 stderr로 분리하고, 오류에는 에이전트가 분기할 수 있는 고정된 코드가 포함된다. 도움말은 text, completion은 artifact, 명령 실행은 passthrough로 구분한다. `devtools schema COMMAND`의 `output_mode`에서 출력 종류를 확인한다. 공통 필드와 이전 버전의 JSON 경로 변경은 [CLI 출력 계약](cli-output.md)을 따른다. 응답의 `schema_version`은 도구가 제공하는 envelope 버전이며 사용자 설정값이 아니다.

값 조회·등록 등 일반 데이터 명령은 대화형 질의를 요구하지 않는다. 명시 stdin은 데이터 입력 경로다.
vault 초기 설정·명시 해제와 대화형 profile 전송은 암호 입력이나 허용한 OS 확인이
필요할 수 있다. 자동화에서는 파일·stdin 입력을 명시하고 기존 해제 세션을 재사용한다.
일반 조회·실행이 암호나 OS 확인을 자동으로 기다린다고 가정하지 않는다.
[로컬 secret 보호](secret-protection.md)와 아래 전송 안내를 따른다.
Windows의 hosts 승격·OS 인증서 신뢰는 별도의 사용자 확인이 필요하다.
[Profile 이동](profiles.md)과 [Windows 권한 안내](windows.md#local-https-and-permissions)를 따른다.

`command run`은 데이터 조회 명령과 출력 계약이 다르다. 실행 준비 중의 실패는 devtools의 오류로 반환하고, 자식 프로세스가 실행된 뒤에는 그 프로세스의 출력과 종료 상태를 전달한다.

명령별 입력·출력 JSON 필드는 `devtools schema COMMAND`에서 확인하고, 기능별 오류 코드는 각 사용 계약을 참고한다. 스키마의 `args`는 위치 인자, `child_args`는 `--` 이후 인자를 뜻한다. `aliases`에는 같은 동작을 하는 별칭이 포함된다.

| 작업 | 성공 응답의 `data` |
| --- | --- |
| var·sec 등록/제거, env 생성/삭제 | `profile`, `changed` |
| var·sec 목록 | `profile`, `items` |
| var 값 조회 | `profile`, `value`, `metadata` |
| env 목록 | `profile`, `items` |
| command 목록 | `profile`, `items` |
| command 상세 조회 | `profile`, `item` |
| project 상세 조회 | `item`, `paths` |
| init | `item`, `changed` |

var·sec 목록의 `items`와 var 조회의 `metadata`에는 `key`, `kind`, `source`, `overrides`가 포함된다. `source`는 `common` 또는 `env`이며, `overrides`는 선택한 env 값이 공통 값을 덮어썼는지 나타낸다.

| 오류 코드 | 의미 |
| --- | --- |
| `env_not_found` | 선택한 env 생성 필요 |
| `env_not_empty` | 삭제할 env에 직접 설정한 값이 남아 있음 |
| `key_not_found` | 선택한 범위에 조회할 일반 변수 값이 없음. `values pull`·`values push`에서는 고른 키가 가져올 쪽에 없거나(`not_in_remote`, `not_in_vault`), 고른 env가 공통 값을 물려받기만 하거나(`inherited`), 공유한 적이 없음(`not_shared`) |
| `kind_conflict` | 해당 키가 다른 종류로 등록되어 있음 |
| `storage_error` | 전역 저장소 접근 또는 권한 확인 실패 |
| `invalid_storage` | 저장 데이터 형식 오류. `details.reason`이 `links_unreadable`이면 공급자 연결 기록만 읽을 수 없음; `values unlink`로 지우고 다시 연결 |
| `key_missing` | vault 키를 찾을 수 없음. `details.reason`이 `vault_uninitialized`면 아직 vault를 만들지 않음; remedies의 `vault init` 실행 |
| `provider_not_linked` | 이 env에 연결한 공급자 위치가 없음; `facts.remote_choices`에서 골라 `--remote-project`와 `--remote-env` 지정. `details.reason`이 `project_not_created`면 공급자가 새 프로젝트를 만들지 않음 |
| `provider_link_conflict` | 이미 연결된 위치와 다른 위치를 지정함; `facts.remote`가 현재 연결이며 `values unlink`로 해제 |
| `provider_cli_missing` / `provider_cli_outdated` | 공급자의 공식 CLI가 없거나 `facts.expected_version`보다 오래됨; remedies의 설치·업데이트 명령 실행 |
| `provider_login_required` | 공급자에 로그인하지 않았거나(`details.reason` `signed_out`), 만료됐거나(`session_expired`), 터미널에서 시작한 로그인을 마치지 않음(`login_not_completed`) |
| `provider_access_denied` | 로그인한 계정으로 해당 위치를 읽을 수 없거나 위치가 없음; `details.reason`이 `write_denied`면 값을 바꿀 권한이 없음 |
| `provider_unavailable` | 공급자의 응답을 받지 못함; `details.reason`은 `offline`, `timeout`, `rate_limited`, `server_error`, `invalid_response` |
| `sync_conflict` | 고른 키의 값이 vault와 공급자에서 서로 다름; `facts.sync_items`에서 키 확인. 지우려는 키가 공급자에서 바뀌었으면 `details.reason`이 `remote_changed_after_delete` |
| `key_still_in_vault` | `values push --delete`로 지정한 키가 vault에 남아 있음; remedies의 명령으로 먼저 삭제 |
| `value_not_supported` | 공급자가 그대로 보관할 수 없는 값이라 보내지 않음; `facts.sync_items`의 `reason` 확인 |
| `push_incomplete` | 일부 키만 올리거나 지움; `facts.outcomes`에서 확인하고 같은 명령으로 나머지 처리 |
| `push_outcome_unknown` | 올렸거나 지웠는지 확인하지 못한 키가 있음; `values push --dry-run`으로 양쪽을 비교 |
| `command_not_found` | 이름 명령 또는 실행 파일 탐색 실패 |
| `docker_mode_required` | 선택한 명령이 Compose 대상이라 호스트 바이너리가 실행하지 않음; remedies의 `docker compose exec devtools dvt ...` 실행 |
| `docker_service_unavailable` | `docker serve check`/`docker controller check`가 서비스 소켓에 연결하지 못함; remedies의 `docker compose logs SERVICE`로 원인 확인 |
| `docker_service_running` | 같은 컨테이너에서 이미 다른 `docker serve`/`docker controller` 프로세스가 소켓을 사용 중 |
| `docker_service_failed` | `docker serve`/`docker controller`가 서비스 소켓을 열지 못함 |
| `docker_control_unavailable` | `docker serve check`에서 `docker-control`이 응답하지 않고 실패 조건 기록도 없음(제어 채널 미준비); remedies의 `docker compose -p PROJECT logs docker-control` 실행. `project`·`run` 요청을 보낸 뒤 응답 없이 끊기면 `effects`가 `unknown`, `retry`가 `inspect_first`이며 메시지가 같은 요청을 이어 가거나 작업 상태를 확인할 명령을 알림 |
| `docker_service_refused` | 서비스 소켓이 연결을 효과 전에 거절함: 이미지 사용자(UID 1000)가 아닌 실행(`details.reason` `peer_rejected`, remedies는 `--user` 없이 다시 확인)이나 다른 Compose 프로젝트의 제어 채널(`project_mismatch`) |
| `docker_condition_failed` | 엔진 소켓 미마운트, 소켓 그룹 권한, Engine API 1.48 미만, 작업공간 파일 읽기, `devtools.toml`·Compose 모델 거절 중 깨진 조건 하나; `details.reason`이 조건, `facts.observed`가 감지 값, `facts.state`가 `live` 또는 응답하지 않는 제어 서비스의 마지막 기록(`recorded`)이며 remedies에 설정을 바꾼 뒤 실행할 명령 하나가 있음. Docker 모드의 `project`·`run` 요청이 같은 조건(엔진 미응답 `engine_unreachable` 포함)에서 멈출 때도 같은 형식 |
| `entrance_unused` | 공유 HTTPS 입구를 켰지만 `devtools.toml`에 Compose proxy가 없어 내보낼 CA가 없음; proxy를 추가한 뒤 다시 실행 |
| `host_command_in_docker_mode` | Docker 모드 `devtools` 서비스 안에서 Compose 대상이 아닌 명령을 지정함; remedies의 호스트 `devtools ...` 명령을 호스트에서 실행 |
| `docker_start_held` | Docker 모드 `run`에서 기록 없는 컨테이너의 이름·별칭 겹침, 사라진 기록 볼륨, 준비되지 않은 의존 서비스로 시작을 보류함; remedies의 `docker container rm -f -v ID`, `... project up SERVICE --new-volume VOLUME` 또는 의존 서비스 로그 명령 하나. `project up`·`restart`는 `project_operation_failed`로 끝나며 `details.causes`의 항목이 같은 코드와 명령을 가짐 |
| `docker_start_failed` | Docker 모드 `run`에서 이미지 없음, 엔진의 생성·시작 거절, 소스 복사 실패, 준비 실패로 서비스나 작업을 시작하지 못함; `project up`·`restart`는 `project_operation_failed`로 끝나며 `details.causes`의 항목이 같은 코드와 명령을 가짐 |
| `docker_control_failed` | 제어 서비스가 요청을 처리하던 중 기록·내부 오류로 끝남; `project up`·`restart`·`down`은 같은 `--request-id`로 다시 보내면 기록한 단계부터 이어서 처리하고, `run`은 다시 실행 |
| `execution_failed` | 자식 프로세스 시작 실패 |
| `requirements_failed` | 선언한 명령 필수 조건이 충족되지 않음; details.checks로 원인 확인 |

## 로컬 저장과 secret 보호 범위

vault 지원 빌드는 secret을 로컬 암호화하고 OS 보호 또는 명시 암호 기반 세션으로
키를 보호한다. 공개 var와 이름·종류 등 메타데이터는 숨기지 않는다. setup·잠금·복구와
기존 평문 자료의 전환은 [로컬 secret 보호](secret-protection.md)를 따른다. 이 기능이
없는 설치 빌드는 이전 평문 저장 동작을 유지하므로 설치 CLI의 schema를 확인한다.

Unix의 `0700` 디렉터리/`0600` 파일과 Windows의 private DACL을 유지한다.
Windows는 현재 사용자·SYSTEM, AppContainer에서는 해당 컨테이너 SID도 허용한다. [Windows 경로 제한](windows.md#storage-and-processes)과 별도
[암호화 백업](backup.md)은 계속 적용된다.

실행은 실제 전달할 값을 old stop 전에 고정한다. vault 잠금은 새 보호 실행을 막지만
이미 실행 중인 앱 환경을 회수하지 않는다. non-TTY/capture의 기본 마스킹은
[정의한 출력 경로](output-protection.md)에 적용된다. 앱 파일·네트워크·임의 변환이나
같은 사용자 권한의 의도적인 접근을 막는 sandbox는 아니다.

실행에 전달된 입력과 변경 대기·자동 교체 상태, 응답 필드의 의미는
[프로세스 관리](processes.md#값-변경-알림과-자동-반영)를 따른다.
