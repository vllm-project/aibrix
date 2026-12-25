# Copyright 2026 The Aibrix Team.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
# 	http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

import pytest

from aibrix.openai_frontend.frontend.fastapi.middleware.api_restriction import (
    RestrictedFeatures,
)


def test_space_after_comma_names_the_same_apis():
    restricted = RestrictedFeatures(
        [("inference, model-repository", "x-key", "x-value")]
    )

    assert list(restricted.RestrictionDict()) == ["inference", "model-repository"]


def test_leading_space_is_stripped():
    restricted = RestrictedFeatures([(" inference", "x-key", "x-value")])

    assert list(restricted.RestrictionDict()) == ["inference"]


def test_trailing_comma_is_ignored():
    restricted = RestrictedFeatures([("inference,model-repository,", "k", "v")])

    assert list(restricted.RestrictionDict()) == ["inference", "model-repository"]


def test_unknown_api_is_reported_without_padding():
    with pytest.raises(ValueError) as excinfo:
        RestrictedFeatures([("inference, nope", "k", "v")])

    assert "Unknown API 'nope'" in str(excinfo.value)


def test_empty_list_is_rejected():
    with pytest.raises(ValueError) as excinfo:
        RestrictedFeatures([(",", "k", "v")])

    assert "at least one API name" in str(excinfo.value)
