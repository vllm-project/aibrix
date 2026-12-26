=========================================
Testing KV Event Synchronization
=========================================

Overview
--------

This guide describes how to run the tests for the KV cache event
synchronization system in AIBrix. These tests cover the ZMQ client, the
event decoders, the event manager, and the sync prefix-cache indexer.

There is no dedicated KV event sync suite under ``test/e2e``. To exercise the
feature on a cluster, follow the Deployment section of
``website/content/docs/en/features/scaling-performance/kv-event-sync.mdx``. For the general
end-to-end setup, see ``test/README.md``.

Prerequisites
-------------

1. **Go**, at the version in ``go.mod``
2. **ZMQ libraries** (required for tests built with the ``zmq`` tag):

   - Ubuntu/Debian: ``sudo apt-get install -y libzmq3-dev pkg-config``
   - macOS: ``brew install zeromq pkg-config``
   - Verify: ``pkg-config --cflags --libs libzmq``

3. **CGO enabled** (``CGO_ENABLED=1``), because the ZMQ client uses cgo

Running Tests
-------------

ZMQ-Tagged Tests
~~~~~~~~~~~~~~~~

.. code-block:: bash

   # Runs ./pkg/kvevent/... and ./pkg/cache/... with the zmq build tag
   make test-zmq

   # The same packages with a coverage report
   CGO_ENABLED=1 go test -tags=zmq -coverprofile=kv-sync.out \
     ./pkg/kvevent/... ./pkg/cache/... -count=1

Sync Indexer Tests
~~~~~~~~~~~~~~~~~~

The sync prefix-cache indexer tests have no build tag and also run as part of
``make test``.

.. code-block:: bash

   go test ./pkg/utils/syncprefixcacheindexer/... -count=1

Benchmarks
~~~~~~~~~~

.. code-block:: bash

   go test -run '^$' -bench=. -benchmem ./pkg/utils/syncprefixcacheindexer/

Test Locations
--------------

- ``pkg/cache/kvcache/*_test.go``: ZMQ client, MessagePack decoder, and vLLM
  and SGLang wire-format compatibility tests
- ``pkg/kvevent/*_test.go``: event manager, handler, and subscription tests
- ``pkg/cache/kv_event_manager_validation_test.go``: event manager
  configuration validation
- ``pkg/utils/syncprefixcacheindexer/*_test.go``: sync indexer tests,
  including stress tests and benchmarks

Debugging
---------

For problems on a running cluster, such as initialization failures, events
not being published, or connection issues, see the Troubleshooting section of
``website/content/docs/en/features/scaling-performance/kv-event-sync.mdx``.

Component Logs
~~~~~~~~~~~~~~

.. code-block:: bash

   # Gateway logs
   kubectl logs -n aibrix-system -l app=gateway-plugins --tail=100

   # Controller logs
   kubectl logs -n aibrix-system -l control-plane=controller-manager --tail=100

ZMQ Build Errors
~~~~~~~~~~~~~~~~

.. code-block:: bash

   # Ensure ZMQ is properly installed
   sudo apt-get update && sudo apt-get install -y libzmq3-dev pkg-config

   # Verify installation
   pkg-config --cflags --libs libzmq

   # For build issues, ensure CGO is enabled
   export CGO_ENABLED=1

   # Build with explicit tags
   go build -tags="zmq" -v ./cmd/plugins
