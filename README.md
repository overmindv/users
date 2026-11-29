# Users

Users - identity service платформы Overmindv. Он владеет пользователями, паролями, профилями, ролями и выпуском JWT.

## Функционал

- регистрация обычных пользователей;
- вход по email и паролю;
- [Ed25519/JWKS и ротация ключей](docs/signing-keys.md) с короткими access JWT (включается отдельно);
- [восстановление доступа и подтверждение email](docs/account-recovery.md) через одноразовые токены и SMTP outbox (включается отдельно);
- получение и обновление профиля пользователя;
- soft delete пользователя;
- список пользователей для администраторов;
- назначение и снятие роли `admin`;
- bootstrap первого суперпользователя при старте.
- безопасный публичный профиль и авторизованный поиск по username, имени и фамилии;
- установка и удаление `avatar_file_id` с transactional outbox для Media.

## Бизнес-логика

Обычный пользователь может читать доступный контент через frontend, но не управляет каталогом и другими пользователями. Администратор имеет все права обычного пользователя и может выполнять admin-only операции через api-gateway. Суперпользователь создаётся первым bootstrap-аккаунтом, всегда считается администратором и нужен для назначения первых админов.

Users является единственным источником истины по ролям пользователей. api-gateway читает роли из JWT и прокидывает запросы управления пользователями обратно в Users.

### Права рецензирования по темам

Для включения внутреннего API задай `USERS_ENTITIES_URL` и отдельный
`USERS_REVIEW_GRANTS_TOKEN` (32-256 печатных символов без пробелов). Если обе
переменные пусты, маршруты не регистрируются. Если задана только одна, сервис
не стартует. Не проксируй эти маршруты через публичный gateway.

- `PUT /internal/review-grants/{topic_id}/{user_id}` выдает право. Нужен JWT
  действующей сессии администратора и тело
  `{"reason":"qualification_verified"}` или `{"reason":"editorial_assignment"}`.
  Выдать право себе нельзя. Тема должна быть активна в Entities.
- `DELETE /internal/review-grants/{topic_id}/{user_id}` отзывает право.
  Причины: `assignment_ended`, `access_review`. Отзыв не зависит от Entities.
  Обе операции возвращают `204`. Повтор без изменения состояния не добавляет
  запись в `user_security_audit`.
- `GET /internal/review-grants/{topic_id}?limit=50&after=<uuid>` возвращает
  `user_ids` в порядке UUID и `next_after` при наличии следующей страницы.
  Максимальный размер страницы: 100. На первой странице `after` не нужен.
- `POST /internal/review-grants/{topic_id}/check` принимает
  `{"user_ids":[...]}` (до 64 UUID) и возвращает `user_ids` с действующим правом.

Чтение требует `Authorization: Bearer <USERS_REVIEW_GRANTS_TOKEN>`. Удаленные
аккаунты не попадают в ответы. API не выдает профиль и не считает рейтинг.
Источник кандидатов отдельно проверяет активность темы и получает рейтинг.

Связью пользователя с аватаром владеет Users. Перед изменением сервис проверяет готовый публичный avatar-файл через Media, затем атомарно сохраняет `avatar_file_id` и outbox-событие. Процесс `users-worker` идемпотентно переключает binding в Media; поэтому временная недоступность Media не приводит к потере изменения.

## Запуск

Локально сервис запускается в составе общего окружения из `infra`:

```bash
cd ../infra
cp .env.example .env
make up
```

Для разработки самого сервиса:

```bash
make generate
make test
make integration
make build
```

API и worker используют разные процессы одного image. Для локального запуска worker требуется `MEDIA_URL`, `MEDIA_USERS_TOKEN`, `USERS_WORKER_HTTP_ADDR` и применённая миграция `202608170001_user_avatars.sql`.

Миграции не создают демо-аккаунты. Для проверки списка пользователей укажите в
`DEMO_DATABASE_URL` DSN отдельной локальной БД и после миграций выполните:

```bash
psql "${DEMO_DATABASE_URL:?укажите локальную БД}" -X -v ON_ERROR_STOP=1 -1 -f seeds/demo_users.sql
```

Эти записи не имеют ролей и не допускают входа. Если старые демо-пользователи уже
есть в БД, обновление их не удалит. Не используйте такую БД для пилота без проверки записей.

PostgreSQL component-тесты требуют отдельный DSN и запускаются командой:

```bash
make ctest COMPONENT_TEST_DSN='postgres://postgres:postgres@localhost:5432/users?sslmode=disable'
```


## Лимиты входа

PostgreSQL `login_throttle_buckets` хранит общие для реплик fixed-window лимиты:
`LOGIN_MAX_ATTEMPTS=5` по email (1–10000), `LOGIN_IP_MAX_ATTEMPTS=100` по IP
(1–100000), `LOGIN_THROTTLE_WINDOW=15m` (1s–24h). Миграции обязательны до запуска.
Рестарт не сбрасывает счётчики. При ошибке хранилища вход запрещён. Успешный вход
обнуляет только email. Истёкшие окна обновляются атомарно; cleanup каждого API
удаляет не более 1000 старых записей в минуту, не трогая активные запросы.

В БД сохраняются HMAC-SHA256 идентификаторы вместо email/IP. `JWT_SECRET` должен
совпадать на всех репликах и gateway; его ротация начинает новые окна.
Gateway подписывает `X-Login-Client-IP` и `X-Login-Client-Time` заголовком
`X-Login-Client-Signature`; users проверяет подпись и возраст до 60 секунд
(допускается 5 секунд вперёд). Нужны синхронизированные часы. Без валидной подписи
используется TCP peer. XFF/Forwarded не доверяются. За reverse proxy IP-квота
общая для его адреса; отдельное доверие proxy в этой реализации не настраивается.
Публичная GraphQL-схема поля IP не содержит. Идентификаторы/подписи не логируются.

## Генерация Jet из PostgreSQL

`make jet-db` запускает выделенную Compose-базу PostgreSQL 17 на
`127.0.0.1:55437` и применяет миграции из `migrations/`. Для генерации
экспортируйте DSN этой fixture в текущую оболочку. В локальной fixture роль и
база называются `users_jet`, пароль отсутствует.

```sh
make jet-db
export JET_DATABASE_DSN='postgres://users_jet@127.0.0.1:55437/users_jet?sslmode=disable'
make jet-generate
make jet-check
```

Jet v2.15.0 закреплён в `go.mod` вместе с CLI tool. Генератор читает live-схему
`JET_SCHEMA` (по умолчанию `public`). После добавления миграции примените её
к fixture, перегенерируйте `internal/adapter/postgres/generated/{model,table}`
и закоммитьте diff вместе с миграцией. Файлы охватывают таблицы приложения,
за исключением служебной `goose_db_version`. Имя базы не входит в пути.
Генерация проверяет полный набор таблиц во временном каталоге до замены
артефакта. `make jet-check` сравнивает каталоги и завершается ошибкой при
дрейфе. CI выполняет эту проверку после миграций и component-тестов.

Repository использует generated columns и `FromSchema("")` для соблюдения
`search_path` pgx. Jet строит statement, pgx передаёт SQL и параметры
раздельно и управляет транзакциями. Для `ILIKE` и JSONB-оператора `->>` имена
операторов заданы константами в Jet-выражениях. Именованные вызовы
`clock_timestamp`, `statement_timestamp` и `set_config` сохраняют семантику
времени и transaction-local actor. `gen_random_uuid`, `jsonb_build_object`,
`substr`, `md5` и функция миграции `users_replay_avatar` также вызываются
через Jet. Операнды строятся из generated columns и параметров; для сравнения
по email/username и batch ID используются явные приведения к `citext` и
`uuid[]`. В предикатах частичных индексов `user_outbox_claim_idx`,
`user_outbox_avatar_version_idx` и `privacy_owner_due` состояния `pending`,
`running`, тип события `user.avatar_changed` и ключ JSON `version` записаны
фиксированными SQL-литералами. Так планировщик распознаёт предикат индекса
даже для generic plan. DDL и функции триггеров принадлежат миграциям.

Порядок обновления артефактов описан в [общей конвенции Jet](https://github.com/overmindv/docs/blob/main/architecture/jet-generation.md).
