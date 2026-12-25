# Docker만으로 Devtools 쓰기

[문서 목록](README.md) · [설정 규칙](configuration.md#docker-모드-compose-대상) · [대시보드](dashboard.md)

호스트에 Devtools를 설치하지 않고, 공식 이미지로 앱과 DB, 워커, 일회성 작업을 실행한다.
Compose 파일에 서비스를 두고 `devtools.toml`이 관리할 서비스와 공개 주소, 값을 연결한다.
`examples/docker`의 세 예제를 복사해 시작한다.

| 예제 | 내용 |
| --- | --- |
| `web` | Vite 개발 서버. 호스트에서 저장하면 새로고침 없이 반영 |
| `api-db` | API와 PostgreSQL, 마이그레이션과 테스트 작업, DB 암호 시크릿 |
| `queue` | API와 Redis 큐, 워커, 결과를 기다리는 일회성 작업 |

## 필요한 것

- Docker Engine API 1.48 이상(Docker Engine 28)과 Docker Compose 2.32.0 이상
- 컨테이너에 마운트할 수 있는 엔진의 Unix 소켓과 그 소켓 그룹의 ID
- Devtools 0.57.0 이상의 이미지. 프로젝트 폴더 마운트, 외부 네트워크와 `restart`, 메모리 제한,
  `read_only`, `cap_drop`, `extra_hosts` 같은
  [실행 설정](configuration.md#docker-모드-compose-대상)은 0.58.0 이상

특정 Docker 제품에 의존하지 않는다. 엔진이 조건을 만족하는지는 부팅할 때 확인하고, 만족하지
않으면 깨진 조건과 다음 명령을 보여 준다. 조직 정책이 소켓 마운트를 막는 환경(예: Docker Desktop의
Enhanced Container Isolation)에서는 관리자가 Devtools 이미지를 소켓 마운트 허용 목록에 넣어야 한다.

`docker-control` 서비스는 엔진 소켓을 가지므로 호스트의 Docker를 모두 제어할 수 있다. 신뢰하는
이미지만 지정한다. 이 서비스는 네트워크 없이 실행되고, 앱 서비스에는 소켓이 전달되지 않는다.

## 처음 실행하기

`web` 예제 디렉터리에서 실행한다. `.env`를 만들고 소켓 그룹을 확인한다.

```sh
cp .env.example .env
docker run --rm -v /var/run/docker.sock:/s busybox stat -c %g /s
```

`.env`에 출력된 숫자를 `DVT_DOCKER_GID`로 적고, `DEVTOOLS_IMAGE`의 `VERSION`을 `v`를 뺀
[Devtools 릴리스](https://github.com/jinyongp/devtools/releases) 버전으로 바꾼다. rootless 엔진처럼
소켓이 다른 곳에 있으면 위 명령의 경로를 바꾸고 `DVT_DOCKER_SOCKET`에도 같은 경로를 적는다.
이어서 앱 이미지를 빌드하고 Devtools를 부팅한 뒤 서비스를 시작한다.

```sh
docker compose --profile managed build
docker compose up -d --wait
docker compose exec devtools dvt project up web
```

`up --wait`가 실패하면 다음 명령이 이유와 해결 명령을 하나씩 알려 준다.

```sh
docker compose exec devtools dvt docker serve check
```

HTTPS 주소를 열기 전에 프로젝트의 공개 인증서를 내보내 브라우저나 OS에 신뢰하는 인증 기관으로
등록한다. 프로젝트마다 한 번이면 된다.

```sh
docker compose exec devtools dvt proxy ca export --output /tmp/ca.pem
docker compose cp devtools:/tmp/ca.pem ./ca.pem
```

주소는 `project status`에 나온다. 대시보드는 로그인 링크로 연다.

```sh
docker compose exec devtools dvt project status
docker compose exec devtools dvt dashboard
```

호스트에서 저장한 소스를 컨테이너로 보내려면 다음 명령을 켜 둔다. 꺼져 있던 동안 바뀐 파일은
`project up web`으로 컨테이너를 교체하면 반영된다.

```sh
docker compose --profile managed watch --no-up
```

## API와 데이터베이스

`api-db` 예제에서 같은 방법으로 `.env`를 만들고 부팅한다. DB 암호는 vault에 저장하고, Devtools가
시작할 때 `/run/secrets` 파일로만 전달한다. `vault init`은 vault를 여는 암호를 정하게 한다. Devtools는
이미지를 빌드하거나 받지 않으므로, 앱 이미지를 빌드하고 DB 이미지를 받는 것부터 한다.

```sh
docker compose --profile managed build
docker compose pull db
docker compose up -d --wait
docker compose exec devtools dvt vault init --backend passphrase
docker compose exec devtools dvt vault unlock
openssl rand -hex 24 | docker compose exec -T devtools dvt sec set DB_PASSWORD --stdin
docker compose exec devtools dvt project up api
docker compose exec devtools dvt run migrate
docker compose exec devtools dvt run test
```

`project up api`는 `depends_on`에 있는 DB를 먼저 시작하고 준비되기를 기다린다. `run`은 작업의 출력과
종료 코드를 그대로 돌려준다. `devtools` 컨테이너를 다시 만들면 vault를 다시 연다.

## 큐와 워커

`queue` 예제는 저장한 변수를 워커에 전달하고, 작업 하나가 결과를 받을 때까지 기다린다.

```sh
docker compose --profile managed build
docker compose pull redis
docker compose up -d --wait
docker compose exec devtools dvt var set GREETING --value hello
docker compose exec devtools dvt project up api worker
docker compose exec devtools dvt run job
docker compose exec devtools dvt project logs worker
```

## 멈추기와 지우기

앱 서비스를 먼저 내린 뒤 Devtools를 내린다. 볼륨의 데이터와 저장한 값은 남는다.

```sh
docker compose exec devtools dvt project down
docker compose down
```

`docker compose down -v`는 이 프로젝트의 Devtools 상태(값, vault, 작업 이력, CA, 생성 기록)를
초기화한다. DB 같은 서비스 볼륨은 Devtools가 만들었으므로 지우지 않는다. 다음에 부팅하면
`project status`가 기록 없는 볼륨과 지우는 명령을 보여 준다.

## 여러 체크아웃을 함께 쓰기

체크아웃마다 `.env`의 `COMPOSE_PROJECT_NAME`을 다르게 정한다. 컨테이너, 볼륨, 주소와 Devtools
상태가 모두 나뉜다. `docker compose -p`는 그 명령에만 적용되어, 문서와 Devtools가 안내하는 명령이
다른 프로젝트를 가리키게 되므로 쓰지 않는다.

여러 프로젝트를 포트 번호 없는 주소로 열고 인증서를 한 번만 등록하려면 각 `devtools.toml`에 다음을 추가한다.
Devtools 0.59.0 이상이 필요하고, 실행 중이면 몇 초 안에 적용된다.

```toml
[ingress]
shared = true
```

이어서 `project status`에서 새 주소를 확인하고, 공유 인증서를 새 파일로 내보내 등록한다.

```bash
docker compose exec devtools dvt proxy ca export --output /tmp/shared-ca.pem
docker compose cp devtools:/tmp/shared-ca.pem ./shared-ca.pem
```

Compose 파일에서 네트워크 정의를 바꿀 때는 먼저 `docker compose down`을 실행한다. 공유 입구가 연결된
네트워크는 `docker compose up`만으로 다시 만들 수 없다. 443 포트를 쓸 수 없을 때의 동작과 도메인별 인증서는
[설정 규칙](configuration.md#docker-모드-compose-대상)에 있다.
