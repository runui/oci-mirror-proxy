# Тестирование

## Запуск проверок

`make check` запускает проверку форматирования, vet и тесты, включая обнаружение гонок. `make fuzz` выполняет фаззинг анализатора путей; фаззинг конфигурации и каталогов можно запускать отдельно:

```sh
go test ./internal/config -run '^$' -fuzz FuzzDocumentMerge -fuzztime 30s
go test ./internal/cli -run '^$' -fuzz FuzzRemoteJSON -fuzztime 30s
```

Для статического анализа установите версию `staticcheck`, совместимую с инструментарием Go проекта, и выполните `make staticcheck`.

## Ручной базовый тест (реальный исполняемый файл, без dockerd)

Отдельный тестовый реестр предоставляет `library/hello:latest` для локальных проверок без Docker. Запустите его и дождитесь строк `url=` и `blob=` в `$D/fake.out` перед выполнением клиентских команд:

```sh
make build
D=$(mktemp -d)
dist/oci-mirror-proxy init --config $D/config.yaml
go run ./internal/testutil/fakeregistry/cmd/fakeregistry > $D/fake.out &   # дождитесь строки url=
dist/oci-mirror-proxy serve --config $D/config.yaml --admin-socket $D/admin.sock --log-level debug &
dist/oci-mirror-proxy upstream add --admin-socket $D/admin.sock --id fake --url "$(sed -n 's/^url=//p' $D/fake.out)"
curl -i http://127.0.0.1:24817/v2/
curl -i http://127.0.0.1:24817/v2/library/hello/manifests/latest
curl -i -H 'Range: bytes=0-11' "http://127.0.0.1:24817/v2/library/hello/blobs/$(sed -n 's/^blob=//p' $D/fake.out)"
dist/oci-mirror-proxy status --admin-socket $D/admin.sock
```

## Проверка восстановления слоёв

HTTP-тесты имитируют остановку передачи слоя, отклоняют неверные диапазоны и проверяют SHA-256 после смены источника. Тесты планировщика охватывают отмену, задержки повторных попыток и медленное чтение клиентом. Бенчмарк копирует слой размером 1 МиБ из памяти и измеряет накладные расходы прокси независимо от скорости сети.

```sh
go test -race ./internal/app -run 'TestSlowBlobReachesFifthUpstream|TestAdaptiveRecoversAfterResume'
go test -race ./internal/scheduler -run Adaptive
go test -run '^$' -bench Adaptive -benchmem ./internal/scheduler
```

Для проверки без кэша используйте отдельный демон Docker с пустым каталогом данных. Сохраняйте одинаковыми платформу и дайджест образа. Во время передачи запишите вывод `oci-mirror-proxy downloads --json`, сравните `status --verbose` до и после загрузки и проверьте дайджест из `docker pull`.

## Проверка интеграции с dockerd

На хосте Linux с dockerd выполните [настройку dockerd](https://ocimp.zmide.com/ru/docs/operations/#setting-up-dockerd), затем `docker pull hello-world`. Для rootless-сети см. [rootless dockerd](https://ocimp.zmide.com/ru/docs/operations/#rootless-dockerd).
