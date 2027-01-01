# 프로젝트 설정 편집

[문서 목록](README.md) · [개발환경 진단](doctor.md) · [편집 계약](config-edit-contract.md)

protocol 11 빌드는 `devtools.toml`을 검증하면서 편집하는 명령을 제공한다.
`devtools version`과 `devtools schema config edit`로 설치본의 지원 여부를 확인한다.
기존 파일이 없다면 `devtools init`으로 만든다. 새 설정의 profile 기본값은 실제 디렉터리 이름이다.
다른 이름을 지정하거나 기존 profile을 공유하려면 `--profile sample`을 사용한다.
기존 파일은 덮어쓰지 않는다. 이름 중복과 대화형·비대화형 처리는 [init 계약](init-profile-plan.md)을 따른다.
아래 이름·프로그램은 가상의 프로젝트 예시다.

## 읽고 검증하기

```sh
devtools config inspect
devtools config check
devtools command list
devtools command explain dev:web
```

`inspect`는 파일 경로, 작성 형식, 선언과 revision을 반환한다. 값 저장소나 도구를 실행하지 않는다.
`check`는 TOML 문법·필드·참조 관계를 검사한다. 실패하면 위치와 수정할 조건을 제공한다.
실제 실행 파일·버전·값 등록 상태는 `doctor`로 확인한다.
`explain`은 명령의 최종 실행 설정과 각 설정의 출처를 보여 주며 프로그램을 실행하지 않는다.

`--dir PATH`는 해당 디렉터리부터 상위로 올라가며 가장 가까운 설정을 찾는다.
`--file PATH`로 읽는 JSON은 현재 process 디렉터리 기준이며 프로젝트 기준이 아니다.

## 도구와 preset 선언하기

```toml
profile = "sample"

[tools]
node = { version = "26" }
pnpm = { version = "11.24.0" }
go = {}

[presets.web]
tools = ["node", "pnpm"]

[commands."dev:web"]
exec = ["pnpm", "run", "dev"]
requires = ["web"]

[commands."dev:api"]
exec = ["go", "run", "./cmd/api"]
tools = ["go"]
```

`node = {}`는 이름이 `node`인 실행 파일이 있어야 한다는 사양이다. 버전 제한이나 설치 지시는 없다.
등록만으로 모든 명령의 필수 조건이 되지는 않는다. 명령의 `tools`, preset의 `tools`로 선택한다.
`requires`는 preset 이름을 선택한다. 모든 명령의 공통 선택은 `[defaults]`에만 선언한다.
도구·preset 등록을 defaults로 자동 승격하지 않는다.

`version`은 npm SemVer 범위다. `executable`을 생략하면 도구 이름,
`version_args`를 생략하면 `["--version"]`을 사용한다. 명령의 `tool_overrides`는
선택한 도구 사양 전체를 교체한다. 자세한 합성 규칙은 [설정 모델](cli-config-redesign.md#설정-모델)을 따른다.

### 버전 조건 선택하기

설치본의 `devtools config schema`에서 `$defs.Version`에 `x-npmRange: true`가 있는지 확인한다.
기존 0.30.1 설치본은 정확한 버전 비교만 지원한다. 아래 규칙은 범위 지원 소스의 동작이며,
CLI를 업데이트하지 않고 문서나 Skill만 갱신해도 설치본의 동작은 바뀌지 않는다.

| 표기 | 허용하는 정식 릴리스 |
| --- | --- |
| `26`, `26.x`, `26.*` | 26 계열 |
| `26.12`, `26.12.x`, `26.12.*` | 26.12 계열 |
| `26.12.3` 또는 `=26.12.3` | 정확히 26.12.3 |
| `^26.2.0` | 26.2.0 이상, 27 미만 |
| `~26.12.3` | 26.12.3 이상, 26.13 미만 |
| `>=26 <27` | 두 비교 조건을 모두 만족하는 버전 |
| `26.2 - 26.8` | 26.2.0 이상, 26.9.0 미만 |

`26 || 28`은 26 또는 28 계열을 허용한다. ASCII 공백은 AND, `||`는 OR다.
`^0.2.3`은 0.3 미만, `^0.0.3`은 0.0.4 미만으로 제한된다.
범위는 기본적으로 prerelease를 제외한다. `>=26.1.0-beta.1 <27`처럼 prerelease를
명시하면 같은 26.1.0 tuple의 이후 prerelease를 허용하지만 26.2.0-beta는 허용하지 않는다.
build metadata는 버전 우선순위 비교에 영향을 주지 않는다.

조건은 128 byte 이내이며 빈 문자열·공백만 있는 값·제어문자는 거절한다.
`*`는 모든 정식 버전을 검사한다. 버전 조건을 생략한 도구는 실행 파일의 존재를 검사한다.
설치·전환은 fnm/mise 등 기존 관리자로 수행한다. devtools는 선택된 실행 파일이 조건에 맞는지 검사하며,
`latest`/`lts` 해석이나 `.node-version` 자동 동기화는 하지 않는다.

### 버전 출력 지정하기

기본 검사는 버전만 있는 줄과 제품 헤더의 버전 필드를 읽는다. stdout에 확인된 버전이
있으면 그 값을 사용하고, stdout이 비어 있으면 stderr의 버전도 읽는다. 서로 다른
버전 레코드가 확인되면 `version_ambiguous`로 보고한다.
제품명과 버전만 출력하는 stdout 한 줄 또는 출시일이 있는 첫 제품 헤더도 읽는다.
JSON은 최상위 `version` 문자열과 `ok = true`인 응답의 `data.version` 문자열을 기본으로 읽는다.

도구가 여러 버전을 출력하면 `version_args`에 제품 버전만 표시하는 인수를 지정하거나
`version_output`에서 읽을 스트림과 필드를 지정한다.

- `stream`은 `stdout` 또는 `stderr`다. 스트림만 지정하면 그 스트림에서 기본 레코드 규칙을 적용한다.
- `pattern`은 `version`이라는 이름의 캡처 그룹 하나를 사용하는 Go 정규식이다.
  그 외의 그룹은 `(?:…)`로 묶는다. 여러 줄에서 줄 시작과 끝을 매칭하려면 `(?m)`을 사용한다.
- `json_pointer`는 JSON 문서에서 버전 문자열까지의 경로다. 예를 들어 `/clientVersion/gitVersion`으로 지정한다.
  `pattern`과 `json_pointer` 중 하나를 사용한다.

같은 필드에서 읽은 값이 도구 고유 표기라면 `version_exact`로 문자 그대로 비교한다.
아래는 stderr의 `Release: R2026b` 줄을 읽는 설정이다.

```toml
[tools.vendor]
version_exact = "R2026b"
version_args = ["about"]
version_output = { stream = "stderr", pattern = '(?m)^Release: (?P<version>\S+)$' }
```

`version_exact`을 쓰려면 텍스트 캡처나 JSON 필드를 지정한다. `version`은 범위 비교,
`version_exact`은 정확한 값 비교 중 하나를 선택하는 필드다.

### 기존 버전 설정을 옮길 때

이 변경은 기존 두 구성요소 값의 의미를 바꾼다. 예전 `version = "26.12"`는 정확 문자열 비교였지만
이제 26.12 계열을 허용한다. 옛 의미를 유지하는 예외나 호환성 토글은 없다.
정확 고정이 필요하면 실제 도구 출력과 릴리스를 확인한 뒤 `26.12.3`처럼 완전한 버전을 지정한다.
기존 값에 `.0`을 무조건 붙여서는 안 된다. 출력이 두 구성요소인 도구는 비교할 때 patch 0으로 정규화한다.
`config migrate`는 설정 구조를 이전하며, 이 버전 의미 변경까지 자동 보존하는 기능은 아니다.

## 명령 추가와 부분 수정

argv만 필요한 명령은 다음처럼 추가한다. 이미 있는 이름은 거절한다.

```sh
devtools command add test -- go test ./...
```

추가 필드가 있으면 JSON 파일 또는 명시적인 `--stdin`을 사용한다. 예를 들어
`command.json`에 다음 본문을 작성한다.

```json
{"exec":["pnpm","run","dev"],"requires":["web"]}
```

```sh
devtools command add dev:web --file command.json --dry-run
devtools command add dev:web --file command.json
```

`--dry-run`은 저장하지 않고 실제 적용과 같은 후보를 검증한다. 필요한 tool/preset이
없으면 먼저 등록하거나 아래 batch로 함께 추가한다. `add`는 upsert가 아니다.

수정, 삭제, 이름 변경은 먼저 미리 본 뒤 `data.apply_token`을 아래 `APPLY_TOKEN`에 넣는다.
단일 선언은 `config inspect`의 `data.edit_tokens.commands["dev:web"]`도 쓸 수 있다.
다른 선언과 주석은 최신 파일에서 보존한다. 선택한 필드나 참조, 영향을 받는 명령이
바뀌면 다시 검토한다. 파일 전체를 고정하려면 `--revision REVISION`에 `data.revision`을
전달한다. `--preview-digest`를 지정하면 최종 파일 내용도 일치해야 한다.

```sh
devtools command update dev:web --file patch.json --dry-run
devtools command update dev:web --file patch.json --if-match APPLY_TOKEN
```

`patch.json`에 `{"inject":true}`만 넣으면 나머지 필드는 유지한다. 배열은 전체 교체하고,
선택 필드는 `null`로 제거한다. 필수 필드 제거와 빈 patch는 거절한다.
이름 변경은 `command rename OLD NEW --revision REVISION`, 삭제는
`command remove NAME --revision REVISION`을 사용한다. 다른 선언의 참조를 자동 삭제하지 않는다.

## 여러 변경을 한 번에 저장하기

다음 `edit.json`은 서로 참조하는 도구·preset·명령을 함께 추가한다. 중간 상태를 저장하지 않고
전체 후보의 문법·참조·실행 설정을 검증한 뒤 파일 하나를 게시한다.

```json
{
  "operations": [
    {"op":"tool.add","name":"node","value":{}},
    {"op":"preset.add","name":"web","value":{"tools":["node"]}},
    {"op":"command.add","name":"dev:web","value":{"exec":["node","scripts/dev.mjs"],"requires":["web"]}}
  ]
}
```

```sh
devtools config edit --file edit.json --dry-run
devtools config edit --file edit.json --if-match APPLY_TOKEN
```

같은 resource를 batch에서 두 번 수정할 수 없다. 한 항목이라도 실패하면 저장하지 않는다.
JSON의 모르는 필드·중복 key·잘못된 Unicode·정수가 아닌 숫자 token을 거절한다.
입력은 2 MiB, JSON 중첩은 128단계로 제한한다. `--stdin`은 redirected stdin만 읽으며
`--file`과 동시에 사용할 수 없다. `devtools help config edit`와 `schema config edit`에서
같은 본문 예제와 입력 schema를 확인할 수 있다.

## 기존 requirements 변환과 정렬

기존 `[requirements]`와 `[commands.NAME.requirements]`는 계속 읽는다.
새 registry 선택 필드와 legacy requirements를 혼합하지 않는다.

```sh
devtools config migrate
devtools config migrate --apply DIGEST --revision REVISION
devtools config fmt --check
devtools config fmt --dry-run
devtools config fmt
```

`migrate`의 기본 동작은 미리보기다. 응답의 revision과 `apply_digest`를 각각
`REVISION`, `DIGEST`로 전달해야 저장한다. 모든 명령의 해석 결과가 같을 때만 변환한다.
도구 사양을 등록하고 기존 공통 선택만 defaults로 옮기며, 반복 선택은 preset으로 묶는다.
프로그램 내부의 의존성이나 필요한 설치 명령을 추정하지 않는다.

`fmt`는 공백·작성 형식만 정리한다. preset 추출·버전 변경·migration을 수행하지 않는다.
두 번째 실행은 byte 변경이 없어야 한다. 주석 연결을 보존할 수 없는 편집은
`config_preservation_failed`로 거절한다.

게시 결과를 확정할 수 없으면 `config_commit_uncertain`과 `effects`, `retry:inspect_first`를
반환한다. 무조건 재시도하지 말고 파일을 다시 조회해 후보 반영 여부와 복구 안내를 확인한다.
파일 게시·권한 보존의 자세한 규칙은 [저장 계약](config-edit-contract.md#저장동시성권한)을 따른다.

## 다른 컴퓨터에서 실행하는 설정

protocol 33 빌드는 명령을 SSH로 연결한 다른 컴퓨터에서 실행하는 필드를 읽는다. 이전 빌드는 모르는
필드로 설정 전체를 거절한다.

```toml
[remote]
run_on = ["builder", "local"]
exclude = ["node_modules/", ".env"]

[remote.hosts.builder]
host_env = "BUILDER_HOST"

[commands.build]
exec = ["pnpm", "build"]
run_on = ["builder"]
inputs = ["certs/dev.pem"]
outputs = ["dist"]
```

- `run_on`에는 `local`이나 `remote.hosts`의 이름을 시도할 순서대로 적는다. 명령의 `run_on`이
  `[remote]`의 `run_on`보다 먼저다. 빈 배열과 없는 이름은 거절한다.
- `host_env`는 주소를 읽을 환경변수의 이름이다. 주소는 `devtools.toml`에 적을 수 없다.
- `exclude`는 `.gitignore`와 같은 문법이며 `devtools.toml`이 있는 폴더를 기준으로 한다. 생략과 빈
  배열은 뜻이 다르다. Git 저장소가 아닌 폴더는 이 필드가 있어야 보낼 수 있다.
- `inputs`와 `outputs`는 `devtools.toml`이 있는 폴더 아래의 상대 경로다. 절대 경로, `..`, `.git`은
  거절한다.
- `serve`, `bind`, `compose`를 쓰는 명령의 `run_on`에는 `local`만 적을 수 있다. `[remote]`의
  `run_on`은 이런 명령에 적용하지 않는다.

`command explain NAME`이 적용되는 `run_on`과 그 출처를 보여 준다. 사용하는 방법은
[다른 컴퓨터에서 명령 실행하기](remote.md)를 따른다.

## Docker 모드 Compose 대상

protocol 29 빌드는 Compose 서비스를 관리 대상으로 선언하는 필드를 읽는다. 이전 빌드는
모르는 필드로 설정 전체를 거절하므로 이 필드를 쓰는 프로젝트는 protocol 29 이상의
Devtools를 사용한다. `devtools version`의 `protocol_version`으로 확인한다.

```toml
[compose]
secret_env = { DVT_DB_PASSWORD = "DB_PASSWORD" }

[ingress]
service = "devtools"
port = 8443

[proxies.api]
host = "api.${instance.alias}.${profile}.localhost"
compose = { service = "api", port = 3000 }

[commands.api]
compose = { service = "api" }
secs = ["DB_PASSWORD"]
bind = { PUBLIC_URL = { proxy = "api" } }

[commands.test]
compose = { service = "tools" }
exec = ["pnpm", "test"]
```

- `commands.NAME.compose`의 서비스를 공식 이미지의 `devtools` 서비스가 관리한다.
  `exec`는 선택이며 지정하면 이미지의 명령을 대신한다. 테스트와 마이그레이션처럼 여러 명령이
  같은 서비스를 써도 되지만 요청 하나에는 그중 하나만 쓴다. 의존 서비스로 시작할 때는 서비스와
  이름이 같은 명령, `exec`가 없는 명령, 이름순으로 고른다.
- Compose 대상은 값 선택(`env`, `bundle`, `vars`, `secs`, `requires`, `tools`), `inject`,
  `values_update`, 출력 정책을 쓴다. `bind`는 같은 모드의 proxy(`{ proxy = NAME }`)와
  `template`만 쓴다.
- 호스트 실행 전용인 `ready`(준비는 Compose healthcheck로 판정), `serve`(포트는 Compose가
  게시), `{ port = NAME }` bind, `requirements`, `tool_overrides`는 거절한다.
- `proxies.NAME`은 `port`와 `compose` 중 하나만 쓴다. Compose proxy는 Docker 게이트웨이가
  제공하므로 `listener`와 `dns`를 쓰지 않으며 호스트 route 목록에 나타나지 않는다.
- `[ingress]`는 게이트웨이 서비스와 컨테이너 안 수신 포트를 정하며 생략한
  필드는 위 기본값을 쓴다. `[compose] secret_env`는 Compose 시크릿 환경 이름과 vault
  시크릿 이름을 연결한다.

호스트에 설치한 Devtools는 Docker Engine을 조작하지 않는다. `command list`와
`command inspect`는 Compose 대상을 `mode: docker`로 표시한다. `run`, `project up`,
`process start`, `doctor NAME` 같은 실행·점검 요청은 효과 없이 거절하고, 같은 체크아웃에서
실행할 명령을 하나 안내한다. `process start`는 `project up`으로, `doctor`는 `docker serve check`로
안내한다. Docker 모드의 `run`은 이름 뒤에 붙인 인자를 받지 않으므로 `exec`에 적는다.

```sh
docker compose exec devtools dvt project up api
```

`-p`를 붙이지 않으므로 Compose가 작업 디렉터리에서 위로 올라가며 찾은 Compose 파일의
디렉터리를 기준으로 `COMPOSE_PROJECT_NAME`, `.env`, `name:`, 디렉터리 이름 순서로 프로젝트를
정한다. 하위 디렉터리에서 실행해도 같은 프로젝트를 가리킨다. `--dir`로 다른 체크아웃을 고른
요청의 안내에는 `--project-directory`로 그 체크아웃을 붙인다.
인자 없는 `doctor`는 Compose 대상을 호스트 판정과 요약에서 빼고, 필수가 아닌 검사 하나로
대상 이름과 확인 명령을 알린다. 호스트에서 저장된 실행을 다시 시작할 때 그 명령이 Compose
대상으로 바뀌었다면 호스트에서 실행하지 않고 같은 오류로 거절한다. 바뀌기 전에 호스트에서 시작한
실행이 남아 있으면 `project status`, `project logs`, `project down`이 이름으로 그 실행을 계속
다룬다.

공식 이미지의 `devtools` 서비스 안에서는 `project up`, `restart`, `down`, `status`, `logs`와
`run NAME`이 Compose 대상을 `docker-control` 서비스에 요청한다. 제어 서비스는 요청 ID에서 만든
이름과 표식으로 컨테이너와 볼륨을 만들고, 생성 기록을 엔진 호출 전에 `controller-state` 볼륨에
남긴다. 같은 `--request-id`로 다시 보내면 기록한 단계부터 이어 가며 컨테이너를 중복으로 만들지
않는다. 아직 엔진에 생성 요청을 보내지 않은 실행은 그 사이 바뀐 `devtools.toml`과 Compose
정의를 다시 읽어 준비하고, 이미 만든 컨테이너는 만들 때의 명세로 이어 간다. 의존 서비스(`depends_on`)를 먼저 시작하고 조건을 만족하지 못하면 뒤 서비스를 보류한다.
서비스를 시작하거나 교체할 때마다 `develop.watch`의 `sync` 경로를 `/workspace`에서 새 컨테이너로
복사하므로, Watch가 멈춘 동안 바꾼 파일도 `project up NAME`으로 교체하면 현재 소스로 실행된다.
호스트에서 `docker compose --profile managed watch --no-up`을 실행하면 그 컨테이너에 변경을
동기화한다. 이름 있는 볼륨은 서비스 종료와 교체에서 보존한다.

이름 없는 `project down`은 `devtools.toml`에 남아 있는지와 관계없이 기록된 컨테이너를 모두 내린다.
끝나지 못한 시작이 남긴 컨테이너와 실행 중인 작업도 포함한다. 명령 이름을 바꿨으면 새 이름과
시작할 때의 이름 모두로 찾는다. `run`이 기다리는 동안에도 다른 요청을 처리하며, 실행 중인 작업은
`project status`에 나오고 `project down NAME`으로 멈춘다. 작업 출력은 스트림마다 마지막 1 MiB를
보관하고, 앞부분을 버렸으면 알린다.

관리 서비스의 Compose 정의에는 다음 조건이 있다. 지키지 않으면 시작하기 전에 거절한다.

- 프로젝트의 네트워크는 `devtools`처럼 Compose가 직접 시작하는 서비스도 써야 한다. Compose는 자신이
  시작하는 서비스의 네트워크만 만든다.
- `external: true` 네트워크로 다른 Compose 프로젝트와 통신할 수 있다. Compose처럼 서비스 이름과
  `aliases`로 응답한다. 네트워크가 없으면 만드는 명령을 안내하고, 다른 컨테이너가 같은 이름으로 이미
  응답하면 요청이 섞이지 않도록 시작을 보류한다. 엔진의 `host`, `none`, `bridge`는 쓰지 못한다.
  proxy로 공개하는 서비스는 `devtools`와 같은 네트워크도 써야 한다.
- `depends_on`의 `restart: true`와 `required: false`는 지원하지 않는다.
- `healthcheck`를 적으면 `test`도 적는다. `disable: true`인 서비스는 시작하면 준비된 것으로 본다.
- 볼륨은 이름 있는 볼륨, tmpfs와 프로젝트 안의 폴더나 파일을 쓴다. 외부 볼륨은 쓰지 못한다.
- 폴더와 파일은 `./data`처럼 프로젝트 기준으로 적는다. 컨테이너 안에서 경로를 읽으므로 `~`, `../`,
  호스트의 절대 경로와 프로젝트 밖을 가리키는 링크는 거절한다. 없는 경로는 Compose처럼 root 소유
  폴더로 만들고, `create_host_path: false`면 시작하지 않고 알린다. `propagation`, SELinux(`z`, `Z`)와
  `recursive` 옵션은 쓰지 못한다.
- Windows에서 다른 경로로 읽히지 않도록 이름에 `\`와 `:`를 쓰거나 점이나 공백으로 끝내지 못한다.
- 마운트한 폴더는 변경이 바로 보이므로 `develop.watch`로 다시 보내지 않는다. `.`을 `/app`으로 보내면서
  `./uploads`를 `/app/uploads`에 마운트하면 그 규칙의 `ignore`에 `uploads/`를 적는다.
- 같은 폴더를 여러 profile이 함께 쓴다. profile마다 데이터를 나누려면 이름 있는 볼륨을 쓴다.
- `devtools.toml`, `.env`, `compose.yaml`이나 `docker-compose.yml` 같은 기본 이름의 Compose 파일, `.git`과
  이들이 있는 프로젝트 폴더 자체는 읽기 전용으로만 마운트한다. 컨테이너가 바꾸면 호스트에서 실행할
  내용이 달라지기 때문이다. `COMPOSE_FILE`, `include`, `extends`로 읽는 다른 파일은 검사하지 않으므로,
  그 파일이 있는 폴더는 직접 `read_only: true`로 마운트한다.
- 쓰기 가능하게 마운트한 폴더 안의 경로를 다시 마운트하지 못한다. 컨테이너가 그 경로를 링크로 바꾸면
  다음 시작 때 프로젝트 밖이 마운트될 수 있다.
- `ports`, `privileged`, `devices`, `network_mode`처럼 컨테이너 밖에 닿는 설정과, 이 문서에 없는 설정은
  거절한다.

다음 설정은 Compose와 같은 뜻으로 Docker에 전달한다.

| 설정 | 조건 |
| --- | --- |
| `restart` | `run`으로 실행한 작업에는 적용하지 않는다 |
| `mem_limit`, `memswap_limit`, `mem_reservation`, `cpus`, `pids_limit`, `shm_size`, `ulimits` | |
| `deploy.resources` | `limits`와 `reservations`의 `memory`, `cpus`, `pids`. `replicas` 같은 다른 `deploy` 설정은 거절한다 |
| `read_only`, `tmpfs` | Docker가 막으므로 Compose Watch는 `read_only` 컨테이너에 변경을 보내지 못한다. `develop.watch`에 적은 디렉터리는 `project up NAME`으로 교체할 때 반영되고, 파일 하나를 가리키면 거절한다 |
| `cap_drop`, `cap_add` | `cap_add`에는 Docker가 기본으로 주는 권한만 적는다. 그보다 넓은 권한은 거절한다 |
| `security_opt` | `no-new-privileges`만 쓴다 |
| `extra_hosts` | `host-gateway`도 쓸 수 있다 |
| `init`, `stop_signal`, `stop_grace_period` | |
| `logging` | 드라이버는 `json-file`과 `local`만 쓴다. Devtools가 로그를 다시 읽는다 |
| `expose` | 같은 네트워크에서는 적지 않아도 모든 포트에 접속할 수 있다 |

`restart`로 다시 시작한 컨테이너에도 값을 다시 전달한다. `project up`은 다시 시작하는 중인 서비스를
실패로 보지 않고 준비될 때까지 기다린다. 끝내 준비되지 않으면 마지막 종료 코드를, 메모리 제한을
넘겨 종료됐으면 그 이유를 보여 준다. Docker나 PC를 다시 시작하면 값을 받는 서비스는 값을 기다리며,
`project status`가 다시 시작할 명령을 안내한다.

결과의 `docker` 필드가 실행 ID, 컨테이너 ID와 다음 명령을 담는다.
Devtools 밖에서 지운 컨테이너는 `removed_outside`, Compose가 대신 만든
컨테이너와 기록 없는 Devtools 볼륨은 기록 없는 리소스로 표시하고 자동으로 연결하거나 지우지
않는다. 이름이나 별칭이 겹치면 시작을 보류하고 `docker container rm -f -v ID`를, 기록한 볼륨이
사라졌으면 `project up NAME --new-volume VOLUME`을 안내한다.

생성 기록은 요청한 profile의 ID와 저장 세대별로 따로 둔다. 백업을 복원하면 같은 이름이라도 새
ID를 받으므로, 복원한 profile은 이전 profile이 만든 컨테이너와 볼륨을 자기 것으로 연결하거나
지우지 않는다. 겹치는 서비스는 그 컨테이너를 만든 profile 이름과 함께 보류하고, 이전 profile의
볼륨은 상태에 보고만 한다. 안내한 명령으로 컨테이너를 지우면 새 컨테이너와 볼륨으로 시작하고,
원래 profile로 돌아가면 그 profile의 기록과 볼륨을 그대로 쓴다. 값을 하나도 저장하지 않은
profile의 기록은 첫 값을 저장한 뒤에도 이어진다. 호스트 실행 전용 명령은
`host_command_in_docker_mode`로 거절하고 호스트에서 실행할 명령을 안내한다.

`inject = true`인 Compose 대상과 Compose `secrets`를 쓰는 서비스는 profile 값을 받는다.
`project up`과 `run`은 요청한 명령과 그 의존 서비스 가운데 값을 받는 서비스의 값을 호스트
실행과 같은 규칙(`env`, `bundle`, `vars`, `secs`, 프로젝트의 `bundle`과 `requirements`)으로 읽는다.
`--env`, `--bundle`은 이름을 준 명령에 적용하며, `--env`를 적으면 `inject`가 없는 명령에도 값을
전달한다. 필요한 값이 없으면 아무것도 시작하지 않고 저장할 명령 하나를 안내하며, 값을
받지 않는 서비스는 vault가 잠겨 있어도 시작한다. 값은 두 Devtools 서비스 사이의 제어 소켓으로만
전달되고 컨테이너 생성 설정(`docker inspect`)과 제어 기록에는 남지 않는다. 제어 서비스는 이
Devtools 빌드를 담은 `dvt-launcher-<digest>` 볼륨을 읽기 전용으로 연결해 서비스의 원래 명령
앞에서 실행한다. 런처는 받은 값을 환경변수로 넘기고, Compose 시크릿을 `/run/secrets`의 tmpfs에
선언한 UID·GID·mode로 쓴 뒤(생략하면 서비스 사용자 소유) 서비스 사용자로 전환해 원래 명령을
실행한다. 입력을 확인하지 못하거나 사용자를 찾지 못하면 명령을 실행하지 않고 그 이유를 보고한다.
Compose 시크릿의 `target`은 `/run/secrets` 바로 아래 파일이어야 하며, 이미지는 제어 서비스와
같은 Linux 아키텍처여야 한다. 다른 빌드의 런처 볼륨은 쓰는 컨테이너가 없으면 지우고, 지워진
볼륨은 다음 시작 때 다시 채운다. 한 서비스의 값은 8 MiB, 요청 하나의 값은 16 MiB를 넘을 수
없고, 시크릿 값은 출력에서 가릴 수 있는 크기여야 한다. 넘으면 아무것도 만들지 않고 거절한다.
값을 전달하는 도중 요청이 끊기면, 같은 요청을 다시 보냈을 때 런처가 명령을 시작했는지 확인한다.
시작했으면 그 결과를 이어받아 작업을 다시 실행하지 않고, 시작하지 못했으면 컨테이너를 지운 뒤
다시 실행할 명령을 안내한다.

값을 받는 컨테이너는 런처 때문에 root로 만든다. 서비스의 명령은 선언한 사용자로 실행되고 시작할 때
복사한 소스도 그 사용자가 소유하지만, healthcheck는 root로 실행되며 주입한 환경변수를 보지 못한다.
`cap_drop`으로 버린 권한 중 런처와 root 프로세스가 쓰는 `CHOWN`, `DAC_OVERRIDE`, `KILL`, `SETGID`,
`SETUID`, `SETPCAP`은 컨테이너에 남는다. 런처가 서비스의 명령을 시작하기 전에 버리므로 명령은 선언한
권한만 갖지만, `init`, healthcheck와 `docker exec`는 이 권한을 갖는다. 런처가 스레드를 쓰므로 값을
받는 서비스의 `pids_limit`은 16 이상이어야 한다.
healthcheck에 시크릿이 필요하면 `/run/secrets` 파일을 읽는다. Compose Watch가 나중에 동기화한 파일은
root가 소유한다.

값을 바꾸면 `project up NAME`으로 컨테이너를 다시 만들 때 적용한다. Compose Watch의
`sync+restart`나 `docker restart`로 다시 시작한 컨테이너에는 제어 서비스가 기억한 값을 다시
전달한다. 제어 서비스가 다시 시작된 뒤에는 그 값을 갖고 있지 않으므로, 상태가 값을 기다린다고
표시하고 시작할 때 쓴 `--env`, `--bundle`을 붙인 `project up NAME`을 안내한다. `project logs`와
작업 출력은 받은 시크릿 값을 가린다. 작업 출력은 그 작업이 받은 값으로만 가리므로, 끝나기 전에
제어 서비스가 다시 시작되고 값까지 바뀌었으면 출력을 보관하지 않는다.
제어 서비스가 값을 갖고 있지 않으면 vault 잠금 해제를 안내하고, 시작한 뒤 값이 바뀌었으면
교체를 안내한다. 엔진 권한으로 보는 `docker logs`는 가리지 않는다. Devtools가 보여 주는 출력에서는
런처가 입력을 확인한 줄을 뺀다.

PostgreSQL 이미지는 `POSTGRES_PASSWORD_FILE`의 암호를 데이터 디렉터리를 처음 만들 때만 쓴다.
그 파일이 Compose 시크릿이고 데이터 디렉터리(`PGDATA`, 기본 `/var/lib/postgresql/data`)가 named
volume이나 프로젝트 폴더에 있으면, Devtools는 그 데이터가 처음 받은 시크릿과 profile이 지금 가진 시크릿을 값이 아니라
저장된 값의 ID와 버전으로 기록한다. 시크릿을 바꾸면 컨테이너는 새 파일을 받지만 데이터베이스는 처음
암호를 유지하므로, `project up`과 `project status`가 이를 알리고 `project password NAME` 하나를
안내한다. 이 명령은 실행 중인 컨테이너 안에서 받은 파일로 해당 role(`POSTGRES_USER`, 기본
`postgres`)의 암호를 바꾸며, 암호는 명령줄이나 exec 설정에 나타나지 않는다. 컨테이너가 아직 이전
파일을 갖고 있으면 먼저 `project up NAME`을 안내한다. 볼륨을 새로 만들면 처음부터 다시 기록하고,
Devtools가 만드는 것을 보지 못한 볼륨은 어떤 암호를 갖는지 모르므로 같은 명령을 안내한다. 이
이름들(`POSTGRES_PASSWORD_FILE`, `POSTGRES_USER`, `PGDATA`, `PGPORT`)은 서비스가 보는 순서대로
주입한 값, Compose 환경, 이미지 환경에서 찾는다.

`devtools` 서비스는 Compose proxy를 HTTPS 게이트웨이 하나로 제공한다. Compose에서
`ports: ["127.0.0.1::8443"]`처럼 게이트웨이 포트를 게시하면 Docker가 고른 호스트 포트가 주소에
들어가므로 여러 프로젝트를 동시에 띄워도 겹치지 않는다. `project up`과
`project status`가 현재 주소를 보여 준다. 게시하지 않아도 서비스는 준비 상태가 되고, 주소가
필요한 명령이 추가할 `ports`와 실행할 명령을 안내한다.

- `${instance.alias}`는 처음 시작할 때 Compose 프로젝트 이름으로 정한다. DNS 이름으로 쓸 수 없는
  이름(`_` 포함, `-`로 끝남, 63자 초과)은 고친 이름에 원래 이름의 해시를 붙여 서로 겹치지 않게 한다.
  정한 이름은 `docker compose logs devtools`에 나오고 `instance name NAME`으로 바꾼다.
- 인증서는 프로젝트마다 다른 CA가 발급한다. 브라우저가 있는 기기에 공개 인증서를 한 번 등록한다.

  ```sh
  docker compose exec devtools dvt proxy ca export --output /tmp/ca.pem
  docker compose cp devtools:/tmp/ca.pem ./ca.pem
  ```

- 브라우저는 `*.localhost`를 스스로 루프백으로 보낸다. 이름을 해석하지 못하는 도구에는
  `curl --resolve`처럼 주소를 지정한다.
- 백엔드는 컨테이너의 `0.0.0.0`에서 수신해야 한다. `Host`는 기본으로 `127.0.0.1:PORT`로 바꿔 보내므로
  개발 서버의 허용 호스트를 따로 설정하지 않는다. 공개 이름이 필요하면 `host_policy = "preserve"`를 쓴다.
- `bind = { PUBLIC_URL = { proxy = "api" } }`는 시작할 때의 공개 주소를 환경변수로 전달한다. HMR의
  WebSocket도 같은 주소를 쓴다. `devtools` 컨테이너를 다시 만들면 호스트 포트가 바뀔 수 있다. 그러면
  `project status`가 이전 주소를 받은 서비스에만 `project up NAME`을 안내하고, 다른 서비스와
  볼륨은 그대로 둔다. `bind` 값은 환경변수로만 전달하므로 `exec`에서 쓰려면 `$${PUBLIC_URL}`을
  셸에 넘긴다.
- `[ingress] shared = true`는 0.59.0 이상에서 여러 프로젝트가 443 포트 하나를 함께 쓰게 한다.
  포트 번호가 없는 주소(`https://web.shop.app.localhost`)가 되고, 인증서도 한 번만 등록한다.
  - 처음 켠 프로젝트의 `docker-control`이 `devtools-entrance` 컨테이너를 만들어 `127.0.0.1:443`을
    게시하고 각 프로젝트의 네트워크에 넣는다. 이 컨테이너는 요청한 호스트 이름만 보고 암호화된 연결을
    그대로 프로젝트의 게이트웨이에 넘긴다. 엔진 소켓은 갖지 않으며 앱 컨테이너에서는 접속할 수 없다.
  - `.localhost` 호스트의 인증서는 공유 CA가 발급한다. 이 CA는 `.localhost` 이름에만 유효하도록 제한되어
    키가 유출되어도 다른 사이트의 인증서로 쓸 수 없다. 다른 도메인도 443을 함께 쓰지만 인증서는 지금처럼 프로젝트의
    CA가 발급한다. 그 CA는 `proxy ca export --host HOST`로 내보낸다.
  - 443을 다른 프로그램이 쓰거나 엔진이 열 수 없으면(rootless 엔진의 기본 설정) `ports`로 게시한 포트와
    프로젝트의 CA를 계속 쓰고, `project status`가 이유를 보여 준다. 포트가 비면 1분 안에 443으로 옮긴다.
    이전 주소를 `bind`로 받은 서비스에는 `project up NAME`을 안내한다.
  - 실행 중인 두 프로젝트가 같은 호스트를 쓰면 먼저 등록한 쪽이 443으로 제공하고, 다른 쪽은 자기 포트를
    쓰며 이유를 보여 준다. 입구가 다시 만들어지면 순서가 바뀔 수 있다. 멈춘 프로젝트의 호스트는 넘겨받는다.
  - 쓰는 프로젝트가 없으면 1분 뒤 컨테이너가 스스로 사라진다. CA는 `devtools-entrance` 볼륨에 남으므로 다음에
    켜도 다시 등록하지 않는다. 볼륨을 지우면 새 CA를 만든다.
  - 프로젝트마다 Devtools 버전이 달라도 된다. 새 버전이 더 새로운 입구를 필요로 하면 교체하고, 이전 버전의
    프로젝트는 몇 초 안에 새 입구에 다시 등록한다.
- `[ingress] port`를 바꾸면 Compose의 `ports`도 같은 포트로 바꾸고 `devtools`를 다시 만든다.
  `docker serve check`가 두 값이 다르면 알린다.

Devtools 서비스와 서비스 컨테이너를 다시 만들어도 profile, vault, 변수, 작업 이력은 Devtools 볼륨에,
DB 데이터는 서비스의 named volume에 남는다. vault는 다시 시작한 뒤 잠금 해제가 필요하다.
