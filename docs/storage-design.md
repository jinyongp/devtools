# 저장과 복구 구조

[문서 목록](README.md) · [Profile 호환성](profiles.md#저장-형식-업그레이드와-구버전-실행) · [백업과 복구](backup.md)

이 문서는 저장 계층을 수정할 때 유지해야 하는 경계를 설명한다.
사용자 데이터는 CLI를 통해 변경한다. 파일이 없거나 읽히지 않는다는 이유로
저장소를 초기화하거나 잠금·권한 검사를 생략하지 않는다.

## 잠금과 일관성

프로필 잠금을 기다릴 때는 유지보수 잠금을 반납한다. 획득 후에는 저장소 세대를
다시 확인한다. Task 조회는 WAL의 읽기 범위를 고정하고 구간별로 파일을 검증한 뒤
잠금 밖에서 해석한다. 게시 직전에는 영수증과 실행 소유자, 그 사이 추가된 이벤트를
확인한다. 프로필 전체 조건을 전달하면 이때 최신 리비전과 일치해야 한다.

저장 형식은 v3을 유지한다. 스냅샷과 이력 인덱스는 다시 만들 수 있다. 인덱스를
검증할 수 없으면 원본을 읽는다. 원본 접근 실패와 손상은 오류로 처리한다.
조회 캐시의 projection 버전은 3이다. 구버전 커서가 거절되면 첫 페이지부터 조회한다.

## 소유 경계

`internal/platformfs`는 private 파일·디렉터리, 열린 경로의 동일성과 containment를 검사한다.
Unix 권한과 Windows ACL·handle의 차이는 이 계층에서 처리한다.
Windows AppContainer의 생성·검증은 같은 사용자·SYSTEM·해당 컨테이너 SID 정책을 사용한다.
지원하는 경로와 플랫폼 제약은 [Windows 안내](windows.md#storage-and-processes)를 따른다.

논리 profile 이름과 물리 파일명은 분리한다. `internal/profilekey`가 고정 길이 key와
기존 파일의 해석을 담당한다. 이름 길이를 파일시스템 component 제한에 맞춰 줄이거나
새 경로와 과거 경로를 별개 profile로 해석하지 않는다.

## 잠금과 교체

`internal/maintenance`의 data-root gate를 먼저 획득하고 domain/profile 잠금을 획득한다.
일반 접근은 shared gate, 여러 저장 영역을 교체하는 restore·migration은 exclusive gate를 사용한다.
shared 상태에서 복구가 필요하면 잠금을 놓고 exclusive로 다시 검사한다.
동일 잠금의 승격을 기다리며 교착시키지 않는다. 잠금 대기는 호출 context의 취소를 따른다.

Linux/macOS의 `env list`, `variable list/get`(`var`), `secret list`(`sec`), `values list`는
`AcquireQuery`로 기존 `lock.turnstile`과 `lock`을 읽기 전용으로 열고 같은 shared flock을 잡는다.
기존 저장소가 정상이고 복구할 transaction이 없으면 쓰기 접근 없이 조회한다.
잠금 누락은 기존 `AcquireShared`의 초기화 경로로, pending/orphan은 잠금을 놓은 뒤
기존 exclusive 재검사·복구 경로로 들어간다. 쓰기가 막히면 조회도 실패한다.
읽기·권한·소유권·no-follow 검사 실패를 빈 저장소나 초기화 조건으로 해석하지 않는다.
공개 task/workstream/validation 조회도 전역 `AcquireQuery`를 사용한다.
프로필은 `LockQueryShared`로 기존 turnstile → gate를 O_RDONLY로 열며 같은 writer와 경합한다.
프로필 잠금 누락에만 기존 초기화 경로로 전환한다. 전역 → 프로필 순서를 유지한다.
단일 조회·cursor read는 캐시 생성·정리를 하지 않는다. 새 page/graph publication만
기본 캐시나 명시적 private `--query-cache-dir`에 쓰며, 성공 후 같은 디렉터리의
인식 가능한 만료 snapshot만 metadata 범위 내에서 판독·정리한다.
명시 캐시는 data root와 분리하며 root/parent guard를 읽기와 쓰기에 모두 적용한다.
cursor continuation은 현재 data root·잠금·WAL 없이 고정 revision을 읽는다.
Windows와 다른 조회·변경·실행 및 task의 일반 Read API는 기존 shared gate 계약을 유지한다.

여러 파일을 바꾸는 작업은 복구 가능한 transaction으로 게시한다.
저장 성공 응답 이전에 필요한 flush와 commit 경계를 확인하며,
응답이 실패했다고 디스크 변경이 없었다고 가정하지 않는다.
pending transaction은 domain 접근 전에 복구하거나 명시적인 복구 상태로 차단한다.
암호화 저장소는 해제·인증이 필요한 별도 복구 경로를 사용하고 평문 before-image를 만들지 않는다.
키 준비와 세션 수명 규칙은 [var/sec 계약](var-sec-contract.md)을 따른다.

## Task journal

`internal/tasks`의 물리 저장 형식 v3는 profile별 세대와 head, WAL, materialized snapshot을 사용한다.
논리 이벤트 형식과 물리 저장 형식은 독립적이다. WAL frame의 리비전 연속성,
event sequence, 요청 영수증·context 참조를 검증하고 commit한 변경을 반영한다.
snapshot은 현재 조회를 위한 materialized state이며 이력을 삭제하는 retention 수단이 아니다.

기존 journal의 전환과 최초 변경은 하나의 복구 가능한 게시 경계로 처리한다.
조회·미리보기를 변경으로 해석하지 않는다. backup/restore/cleanup은 내부 파일을
임의 조합하지 않고 task 저장 계층의 논리 snapshot 경계를 사용한다.
오래된 writer의 거절과 복구 절차는 [Profile 호환성](profiles.md#저장-형식-업그레이드와-구버전-실행)을 따른다.

## 외부 공급자 연결과 동기화 기록

프로필 값 문서는 모르는 필드를 거절한다. 연결을 그 안에 넣으면 이전 버전이 프로필을
읽지 못하므로 `value-links/<프로필 ID>.json`에 따로 둔다. `internal/valuesync`가 형식과
상태 판정을, `internal/values`가 저장을 맡는다.

- 연결 위치, 키 이름, 마지막 동기화 시각은 그대로 저장한다. vault가 잠겨 있어도 볼 수 있다.
- 마지막 동기화 값은 저장하지 않고 비교용 지문만 vault 키로 암호화한다. 암호화한 부분에
  연결 위치도 넣어 읽을 때 대조한다. 위치가 다르면 `integrity_failed`로 멈춘다. 고친 위치로
  값이 올라가는 것을 막기 위해서다.
- pull은 값 문서와 이 파일을 한 transaction으로 바꾼다. 읽은 뒤 어느 한쪽이라도 바뀌었으면
  새 상태로 다시 판정한다.
- 프로필 ID를 쓰므로 이름을 바꿔도 유지된다. 백업에는 넣지 않으며, 복원은 새 ID를 만들고
  이전 파일을 지운다. Devtools env를 지우면 그 env의 연결도 지운다.
- 이전 버전은 이 파일을 무시하고 값을 읽고 쓴다. 이전 버전으로 복원하면 쓰지 않는 파일이
  남는다. 새 버전이 저장 도중에 중단되면 새 버전의 명령이 복구할 때까지 이전 버전은
  `recovery_required`로 멈춘다.

## 다른 컴퓨터에서 실행한 명령의 상태

원격 실행은 프로필과 관계없이 데이터 폴더의 `remote` 아래에 상태를 둔다. 다시 만들 수 있는
기록이므로 백업에 넣지 않는다. 지우면 다음 실행이 폴더 전체를 다시 비교한다.

| 위치 | 내용 |
| --- | --- |
| `remote/sender` | 이 컴퓨터와 사용자의 ID. 그쪽에서 사본을 나누는 데 쓴다 |
| `remote/<폴더>/<주소>` | 마지막으로 맞춘 파일과 Git 상태, 받지 않은 실행의 기록. 전송은 이 폴더의 잠금으로 하나씩 한다 |
| `remote/kept` | 여기서도 바뀌어 적용하지 않은 파일. 자동으로 지우지 않는다 |
| `remote/silent` | 대답하지 않은 주소와 그 시각 |

- 폴더와 주소는 해시로 이름 짓고 주소는 그 안의 private 파일에만 적는다.
- 받은 것은 모두 확인한 뒤 한 번에 적용하며, 중단되면 다음 전송이 정리한다.
- 30일 동안 쓰지 않은 폴더는 받지 않은 결과와 진행 중인 전송이 없을 때 지운다.
- 그쪽에서는 `~/.local/share/devtools-remote`만 쓴다. 설치된 devtools의 데이터 폴더와 분리한다.
- 그쪽의 `spare`는 자리만 차지하는 8 MiB 파일이다. 남은 공간이 그보다 적으면 비워서 전송과 실행 기록에 쓰고,
  명령을 시작하기 전과 연결이 끝날 때 다시 채운다. 처음에는 16 MiB 이상 남아 있을 때만 만든다.
- vault 값은 양쪽 모두 디스크에 쓰지 않는다.

## Process 기록과 로그

`internal/services`는 active record, 정상 보관된 execution, 누락과 손상을 구분한다.
보관 marker 또는 유효한 과거 archive proof로 정상 보관을 판정한다.
record가 없다는 사실만으로 빈 execution이나 정상 정리로 처리하지 않는다.
실행 소유권과 lease를 확인하며 저장된 PID만으로 프로세스를 종료하거나 중복 시작하지 않는다.

capture 로그는 private 파일에 append하고 물리 상한에서 compact한다.
조회에는 마지막 1 MiB를 제공하며 영구 감사 로그로 사용하지 않는다.
secret 마스킹은 저장 전 적용한다. 보관과 정리의 사용자 절차는
[프로세스](processes.md), [정리와 보관함](cleanup.md), [출력 보호](output-protection.md)를 따른다.

## 오류와 검증

저장 오류는 공통 [CLI 오류 계약](cli-output.md)을 사용한다. 공개 진단에는
domain·operation·resource와 안전한 OS 오류 정보를 보존하고 비밀 원문을 넣지 않는다.
손상을 빈 목록으로 바꾸거나 접근 거부를 자동 권한 완화로 해결하지 않는다.

변경 시에는 원자 교체 전·후 실패, 응답 유실 후 같은 요청의 재시도,
대기 중 취소, 동시 reader/writer, 구형 저장 형식의 전환과 거절을 확인한다.
플랫폼 API 경계는 [native 검증](development.md#varsec-통합-수용-검증),
설치된 CLI의 복구는 [통합 검증](../verify/README.md)을 사용한다.
