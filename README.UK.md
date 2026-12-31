[![deps.dev](https://img.shields.io/badge/deps.dev-insights-4c8dbc)](https://deps.dev/go/github.com%2Fgoloop%2Fpgc) [![Go Reference](https://pkg.go.dev/badge/github.com/goloop/pgc.svg)](https://pkg.go.dev/github.com/goloop/pgc) [![License](https://img.shields.io/badge/license-MIT-brightgreen?style=flat)](https://github.com/goloop/pgc/blob/v1/LICENSE) [![Stay with Ukraine](https://img.shields.io/static/v1?label=Stay%20with&message=Ukraine%20♥&color=ffD700&labelColor=0057B8&style=flat)](https://u24.gov.ua/)

# pgc

[English](README.md)

`pgc` перетворює SQL-запити з анотаціями на типізований пакет Go для
PostgreSQL. Ти пишеш звичайний SQL. Тип кожного параметра й кожної колонки
результату повідомляє сама база розробки під час підготовки запиту.

Згенерований код імпортує лише стандартну бібліотеку Go (`database/sql`,
`context`, `time` тощо). Сам pgc працює з протоколом PostgreSQL напряму
й не має зовнішніх залежностей. Окремий [пакет `pg`](DOC.UK.md#драйвер-sql)
використовує ту саму реалізацію протоколу для запитів через `database/sql`.

## Встановлення

```shell
go install github.com/goloop/pgc@latest
```

У межах v1 зберігаємо сумісність команд, кодів завершення, `pgc.json`,
формату `pgc.lock.json`, таблиці історії міграцій, URL підключення й
форми згенерованого коду. Подробиці у [довіднику](DOC.UK.md#сумісність).
У CI фіксуй версію, наприклад `@v1.3.0`.

Для збірки потрібен Go 1.24 або новіший. Готові виконувані файли для
Linux, macOS та Windows разом із контрольними сумами є в
[релізах](https://github.com/goloop/pgc/releases).

Для першої генерації потрібна база PostgreSQL. Підійде локальний контейнер.

## Швидкий старт

Запити зручно зберігати поруч із міграціями.

```sql
-- queries/users.sql

-- name: GetUser :one
-- Повертає користувача за первинним ключем.
SELECT id, email, name, created_at
FROM users
WHERE id = $1;

-- name: CreateUser :one
INSERT INTO users (email, name)
VALUES (@email, @name)
RETURNING id, email, name, created_at;
```

Параметри можна записувати як `$1..$N` або `@name`. У другому випадку pgc
сам розставить номери й збереже імена в Go-коді.

Задай URL бази розробки й запусти генерацію.

```shell
export PGC_DATABASE_URL="postgres://user:pass@localhost:5432/app?sslmode=disable"
pgc generate
```

Для локального Unix-сокета пропусти мережевий хост і вкажи теку сокета.

```shell
export PGC_DATABASE_URL="postgres://user:pass@/app?host=/run/postgresql&sslmode=disable"
```

## Драйвер SQL

Додай `github.com/goloop/pgc/pg` до застосунку й імпортуй пакет для
реєстрації драйвера `"pgc"`. Згенерований пакет і далі приймає будь-який
`*sql.DB`. Функція нижче працює з пакетом `db` із попереднього прикладу.

```go
import (
    "context"
    "database/sql"

    "example.com/app/internal/db"
    _ "github.com/goloop/pgc/pg"
)

func create(ctx context.Context, dsn string) error {
    pool, err := sql.Open("pgc", dsn)
    if err != nil {
        return err
    }
    defer pool.Close()
    _, err = db.New(pool).CreateUser(ctx, "ada@example.com", "Ada")
    return err
}
```

У сервісі відкрий один пул під час запуску й використовуй його для всіх
запитів. Через `q.WithTx(tx)` ті самі методи працюють у транзакції.
Драйвер кешує запити разом із визначеними сервером типами параметрів
окремо для кожного з'єднання на строк до хвилини від Parse. Якщо інші
сесії змінюють типи колонок під час роботи, задай `conservative_plans=true`,
щоб уникнути повторного використання застарілих типів. Драйвер повторно
використовує вільні сесії без запиту на очищення.
Перш ніж знову скористатись з'єднанням, дочитай чи закрий результат.
Для роботи зі станом сесії закріпи `*sql.Conn` і прибери зміни перед
поверненням у пул або ввімкни `strict_reset=true`. Для пулу транзакцій задай
`proxy_mode=true`. Вибір хоста, часові пояси, потокове COPY, сповіщення
й дії в разі втрати підтвердження запису описано в
[довіднику](DOC.UK.md#драйвер-sql).

Схема визначає типи. Наприклад, `bigint` дає `int64`, nullable-колонка
`text` дає `*string`, а `timestamptz` дає `time.Time`. Для enum pgc
створює іменований рядковий тип із константами, для `text[]` використовує
`[]string`, зокрема в `WHERE id = ANY($1)`. Домен розгортається до
базового типу.

Усі колонки таблиці разом утворюють модель. Вибірка частини колонок
отримує власну структуру, а одна колонка повертається окремим значенням.
Через `-- embed:` можна вкласти модель приєднаної таблиці. Для виразів,
що не повертають NULL, наприклад `count(...)`, pgc використовує звичайні
значення. За потреби ввімкни теги `json:"column"`, інтерфейс `Querier`
для тестів та `initialisms` для власних скорочень.

## Фонові завдання

Для роботи, що йде після запиту - надіслати лист, перебудувати звіт,
викликати інший сервіс - використовуй
[queue](https://github.com/goloop/queue). Вона зберігає завдання
в PostgreSQL через той самий `*sql.DB`, тож згенерований метод і завдання
можуть бути в одній транзакції. Фіксуються обидва або жодне.

```go
func signUp(ctx context.Context, pool *sql.DB, jobs *queue.Client, email, name string) error {
    tx, err := pool.BeginTx(ctx, nil)
    if err != nil {
        return err
    }
    defer tx.Rollback()

    user, err := db.New(pool).WithTx(tx).CreateUser(ctx, email, name)
    if err != nil {
        return err
    }
    _, err = jobs.InsertTx(ctx, tx, Welcome{UserID: user.ID}, nil)
    if err != nil {
        return err
    }
    return tx.Commit()
}
```

Тут `Welcome` - тип завдання з методом `Kind()`. Передай `*pg.Connector`
драйвера як `queue.Config.Notifier`, і виконавці братимуться за завдання
одразу після фіксації транзакції. Черга тримає таблиці у власній схемі
з власними міграціями, поруч із тими, які застосовує `pgc migrate`.
pgc не потребує черги, а черга не потребує pgc. Дивись
[налаштування спільного пулу](https://github.com/goloop/queue/blob/v1/README.UK.md#разом-із-pgc)
і [довідник](DOC.UK.md#фонові-завдання).

## Команди

```
pgc generate [-c pgc.json] [-d url]  згенерувати пакет Go
pgc check    [-c pgc.json] [-d url]  перевірити актуальність пакета
pgc verify   [-c pgc.json] [-d url]  звірити типи з pgc.lock.json і базою
pgc migrate  [up] [-c pgc.json] [-d url]
                                     застосувати міграції за порядком
pgc migrate status                   показати стан кожної міграції
pgc migrate resolve <file> applied|retry
pgc migrate baseline <last-file>
pgc describe [-d url] "SELECT ..."   показати типи параметрів і колонок
pgc version                          показати версію
```

`pgc migrate` застосовує SQL-файли за порядком імен, кожен у власній
транзакції. Паралельні запуски узгоджуються через advisory lock, а перед
виконанням pgc перевіряє історію. Змінений або вилучений файл застосованої
міграції зупиняє запуск. Власний `COMMIT` у файлі заборонено. Збій
міграції без транзакції потребує явного рішення перед повторним виконанням.
У CI перевіряй код через `pgc check`, а історію через `pgc migrate status`.

**Міграції можна включити у виконуваний файл Go.**
[Пакет `migrate`](DOC.UK.md#вбудовані-міграції) читає довірену `fs.FS`.
Передай теку з `embed.FS` у `migrate.Apply` чи `migrate.Status`. Бібліотека
й CLI використовують однакові контрольні суми, транзакції, блокування
та історію.

**Для повторної генерації достатньо знімка.** `pgc generate` записує
відповідь сервера в `pgc.lock.json`. Додай файл до репозиторію, щоб
генерувати той самий пакет без URL бази в новій робочій копії, CI або
під час збірки контейнера. Зміна запиту робить старий запис непридатним.
На машині з доступом до бази запускай `pgc verify` для перевірки знімка.

## Документація

[Покроковий посібник](TUTORIAL.UK.md) ([англійською](TUTORIAL.md))
проводить від порожньої теки до робочої програми з міграціями,
анотаціями, генерацією коду й запитами.

[Довідник](DOC.UK.md) ([англійською](DOC.md)) описує міграції, драйвер,
анотації, конфігурацію, типи, NULL, структуру коду й сумісність.

Зміни між релізами в [CHANGELOG.md](CHANGELOG.md).

## Як долучитися

Перед надсиланням змін виконай перевірки.

```shell
gofmt -l .
GOWORK=off go vet ./...
GOWORK=off go test -race -count=1 ./...
```

Інтеграційні тести створюють і видаляють бази та використовують розширення
`citext`. Запускай їх лише на тимчасовому сервері з правами на створення
баз і ролей.

```shell
docker run -d --rm --name pgc-test -e POSTGRES_PASSWORD=test \
  -p 127.0.0.1:55432:5432 postgres:17-alpine
PGC_DATABASE_URL="postgres://postgres:test@127.0.0.1:55432/postgres?sslmode=disable" \
  GOWORK=off go test -race -count=1 -p 1 -tags=integration ./...
```

## Ліцензія

MIT, див. [LICENSE](LICENSE).

## Реліз v1.3.0

Драйвер `pg` тепер повторно використовує іменовані запити для звичайного SQL,
тому дрібні запити й з'єднання таблиць не розбираються і не плануються щоразу
заново. Перед зміною типів колонок під працюючим застосунком увімкни
`conservative_plans=true`.
Подробиці в [CHANGELOG.md](CHANGELOG.md).
