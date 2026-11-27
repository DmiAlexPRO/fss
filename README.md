# FSS — File Storage Service

Веб-приложение для хранения файлов. Метаданные хранятся в PostgreSQL, содержимое — на диске сервера. Пользователь входит по логину и паролю, загружает несколько файлов одним запросом, видит и скачивает только свои файлы, удаляет выбранные.

- `backend/` — Go 1.26+, `net/http` + `chi`, `pgx`, миграции goose.
- `frontend/` — React, TypeScript, Vite, Ant Design, TanStack Query.
- `frontend` (Nginx) обслуживает HTTPS и проксирует API, `app` — Go API, `db` — PostgreSQL 16.

Устройство системы описано в [ARCHITECTURE.md](ARCHITECTURE.md), HTTP API — в [backend/openapi.yaml](backend/openapi.yaml).

## Запуск

Нужны Docker Engine или Docker Desktop с Linux-контейнерами и Docker Compose v2.33.1+.

```bash
docker compose up --build
```

Автоматически подключается `compose.override.yaml`: одноразовый `local-init` создаёт тома и временные сертификаты, мигратор создаёт схему, `bootstrap-local` заводит учётную запись `local` со случайным паролем. Повторный запуск сохраняет данные, сертификаты и пароль.

Приложение доступно по адресу `https://localhost:8443`. Чтобы браузер доверял сертификату, получите локальный CA и добавьте его в тестовый профиль браузера:

```bash
docker compose run --rm -T --no-deps local-access > browser-ca.crt
```

В Windows PowerShell 5.1 сохраните файл в ASCII, чтобы он не превратился в UTF-16:

```powershell
docker compose run --rm -T --no-deps local-access | Set-Content -Encoding Ascii browser-ca.crt
```

Пароль учётной записи `local`:

```bash
docker compose run --rm -T --no-deps local-access /run/fss/local-access/password
```

Локальные сертификаты действуют 14 дней. `docker compose down` сохраняет данные, `docker compose down -v` удаляет их.

Если нужен порт `443`, задайте `FSS_PUBLIC_ORIGIN=https://localhost`; для других портов origin должен точно совпадать с адресом в браузере.

### Учётные записи

```bash
docker compose run --rm operator account create alice
```

Пароль вводится дважды без отображения. Команды `reset`, `disable`, `enable` и `revoke` принимают логин так же. Сброс пароля и отключение завершают все сессии пользователя. Публичной регистрации и смены пароля из интерфейса нет.

## Настройка

Лимиты задаются переменными окружения или файлом `.env` в корне проекта. Пример — [.env.example](.env.example), единицы, диапазоны и взаимные ограничения — [docs/runtime-configuration.md](docs/runtime-configuration.md). После изменения пересоздайте контейнеры без пересборки:

```bash
docker compose up -d --no-build --force-recreate
```

Сервер проверяет значения при запуске и не стартует с нулевыми, пустыми или противоречивыми лимитами.

| Параметр | По умолчанию |
| --- | --- |
| Типы файлов | Любые, включая архивы, файлы без расширения и пустые файлы |
| Файл / партия / тело запроса | 25 МиБ / 100 МиБ / 101 МиБ |
| Файлов в партии / ID в одном удалении | 10 / 100 |
| Квота пользователя | 2 ГиБ и 1 000 файлов |
| Длина имени файла | До 255 байт UTF-8, без путей и управляющих символов |
| Параллельность | Загрузка: 4 всего, 2 на пользователя; скачивание: 16 и 4 |
| Резерв тома | Не меньше 1 ГиБ или 5% объёма |
| Сессия | 8 часов, 30 минут бездействия, до 5 сессий на пользователя |

Партия публикуется целиком: если хотя бы один файл не прошёл проверку имени, размера, квоты или прав, не сохраняется ни один. Файлы хранятся как есть, без распаковки и обработки. Скачивание всегда отдаёт `application/octet-stream` как вложение с `X-Content-Type-Options: nosniff` и `Cache-Control: no-store`. Антивирусная проверка не выполняется, новые файлы получают `antivirusStatus: not_scanned`.

Интерфейс показывает заполнение личного хранилища числом и прогрессбаром. Значение берётся из `GET /api/storage` и учитывает незавершённые загрузки и ещё не освобождённые после удаления байты.

## Тесты

Backend:

```bash
cd backend
go vet ./...
go test ./...
```

Frontend:

```bash
cd frontend
npm ci
npm run lint
npm run typecheck
npm run api:check
npm test
npx playwright install chromium
npm run test:e2e
```

`npm run test:e2e` проверяет интерфейс в браузере с тестовым API. Сквозной тест против запущенного стенда: `npm run test:e2e:integration` с переменными `FSS_E2E_ORIGIN`, `FSS_E2E_CA_FILE`, `FSS_E2E_LOGIN`, `FSS_E2E_PASSWORD`.

Интеграционные тесты с настоящими PostgreSQL, файловым томом и HTTPS запускаются на Linux:

```bash
bash scripts/check-compose.sh
sudo env FSS_SMOKE_RUN_BACKEND_INTEGRATION=true bash scripts/smoke-linux.sh
```

На Windows `go test` пропускает тесты, которым нужен Linux.

## Развёртывание на сервере

На сервере используются `compose.yaml` и `compose.production.yaml`: образы по digest, заранее подготовленные сертификаты и каталог файлов на диске хоста (`/srv/fss/uploads` → `/app/uploads`). CI на защищённом теге публикует образы и `release/manifest.json`. Все операции выполняет `scripts/ops.sh` с параметрами из `/etc/fss/ops.env`.

| Переменная | Назначение |
| --- | --- |
| `FSS_PUBLIC_ORIGIN` | Публичный HTTPS-origin |
| `FSS_UPLOADS_HOST_PATH`, `FSS_UPLOADS_FS_UUID` | Каталог файлов (`10001:10001`, `0700`) и UUID его файловой системы |
| `FSS_POSTGRES_HOST_PATH`, `POSTGRES_DB` | Каталог данных PostgreSQL (`999:999`, `0700`) и имя БД |
| `FSS_SECRETS_DIR`, `FSS_RELEASE_MANIFEST` | Каталог сертификатов и путь к манифесту выпуска |
| `RESTIC_REPOSITORY`, `RESTIC_PASSWORD_FILE`, `FSS_BACKUP_STAGING_DIR` | Внешний репозиторий резервных копий и временный каталог |
| `FSS_ALERT_TO` | Адрес для оповещений |

Сертификаты в `FSS_SECRETS_DIR` (ключи с правами `0400` для указанного UID):

| Каталог | UID | Файлы |
| --- | --- | --- |
| `frontend/` | 101 | `public.{crt,key}`, `hostname.conf`, `client.{crt,key}` (SAN `frontend`), `ca.crt` |
| `app/` | 10001 | `server.{crt,key}` (SAN `app`), `ca.crt` |
| `postgres/` | 999 | `server.{crt,key}` (SAN `db`), `ca.crt`, `bootstrap-password` |
| `app-db/`, `migrator/`, `operator/` | 10001 | `client.{crt,key}` (CN `fss_app`, `fss_migrator`, `fss_operator`), `ca.crt`; в `operator/` также `password-blocklist.txt` |

`deploy/password-blocklist.dev.txt` предназначен только для тестов; для сервера нужен полный список распространённых и скомпрометированных паролей.

Перед первым выпуском запретите контейнеру frontend новые исходящие соединения:

```bash
sudo iptables -I DOCKER-USER 1 -i fss-edge -m conntrack --ctstate NEW -j REJECT
sudo iptables -I INPUT 1 -i fss-edge -m conntrack --ctstate NEW -j REJECT
```

| Команда | Действие |
| --- | --- |
| `sudo bash scripts/ops.sh deploy` | Проверяет том и сертификаты, делает резервную копию, применяет миграции и запускает сервисы |
| `bash scripts/ops.sh backup` | Останавливает API, снимает дамп БД и архив файлов, возобновляет API и отправляет копию в restic |
| `bash scripts/ops.sh restore-test <snapshot> <path>` | Восстанавливает копию в отдельный проект и сверяет SHA-256 каждого файла |
| `bash scripts/ops.sh monitor` | Проверяет HTTPS, здоровье API, заполнение тома, возраст копии, массовые удаления и сроки сертификатов |
| `bash scripts/ops.sh account <command> <login>` | Управление учётными записями |

Таймеры systemd для резервного копирования, мониторинга и обслуживания лежат в `deploy/systemd/`.
