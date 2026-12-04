load "$LIB_BATS_ASSERT/load.bash"
load "$LIB_BATS_SUPPORT/load.bash"
load ../helpers/steampipe_processes

@test "plugin install" {
  run steampipe plugin install chaos
  assert_success
  steampipe plugin uninstall chaos
}

@test "plugin install from stream" {
  run steampipe plugin install chaos@0.4
  assert_success
  steampipe plugin uninstall chaos@0.4
}

@test "plugin install from stream (prefixed with v)" {
  run steampipe plugin install chaos@v0.4
  assert_success
  steampipe plugin uninstall chaos@0.4
}

@test "plugin install from caret constraint" {
  run steampipe plugin install chaos@^0.4
  assert_success
  steampipe plugin uninstall chaos@^0.4
}

@test "plugin install from tilde constraint" {
  run steampipe plugin install chaos@~0.4.0
  assert_success
  steampipe plugin uninstall chaos@~0.4.0
}

@test "plugin install from wildcard constraint" {
  run steampipe plugin install chaos@0.4.*
  assert_success
  steampipe plugin uninstall chaos@0.4.*
}

@test "plugin install gte constraint" {
  run steampipe plugin install "chaos@>=0.4"
  assert_success
  steampipe plugin uninstall "chaos@>=0.4"
}

@test "create a local plugin, add connection and query" {
  run steampipe plugin install chaos

  # create a local plugin directory
  mkdir $STEAMPIPE_INSTALL_DIR/plugins/local
  mkdir $STEAMPIPE_INSTALL_DIR/plugins/local/myplugin
  # use the chaos plugin binary to get a plugin binary for the local plugin
  cp $STEAMPIPE_INSTALL_DIR/plugins/hub.steampipe.io/plugins/turbot/chaos@latest/steampipe-plugin-chaos.plugin $STEAMPIPE_INSTALL_DIR/plugins/local/myplugin/myplugin.plugin
  # create a connection config file for the new local plugin
  echo "connection \"myplugin\" {
    plugin = \"local/myplugin\"
  }" > $STEAMPIPE_INSTALL_DIR/config/myplugin.spc

  run steampipe query "select * from myplugin.chaos_all_column_types"
  assert_success
  run steampipe plugin list
  assert_output --partial "local/myplugin"
}

@test "start service, install plugin and query" {
  skip
  # start service
  steampipe service start

  # install plugin
  steampipe plugin install chaos

  steampipe query "select 1"

  # query the plugin
  run steampipe query "select time_col from chaos_cache_check limit 1"
  # check if the query passes
  assert_success

  # stop service
  steampipe service stop

  # check service status
  run steampipe service status

  assert_output "$output" "Service is not running"
}

@test "steampipe plugin list" {
    run steampipe plugin list
    assert_success
}

@test "steampipe plugin list works with disabled connections" {
  rm -f $STEAMPIPE_INSTALL_DIR/config/*
  cp $SRC_DATA_DIR/chaos_conn_import_disabled.spc $STEAMPIPE_INSTALL_DIR/config/chaos_conn_import_disabled.spc
  run steampipe plugin list 2>&3 1>&3
  rm -f $STEAMPIPE_INSTALL_DIR/config/chaos_conn_import_disabled.spc
  assert_success
}

@test "plugin list - output table and json" {
  export STEAMPIPE_DISPLAY_WIDTH=100

  # Create a copy of the install directory
  copy_install_directory

  steampipe plugin install hackernews@0.8.0 bitbucket@0.7.1 --progress=false --install-dir $MY_TEST_COPY

  # check table output
  run steampipe plugin list --install-dir $MY_TEST_COPY

  assert_equal "$output" "$(cat $TEST_DATA_DIR/expected_plugin_list_table.txt)"

  # check json output
  steampipe plugin list --install-dir $MY_TEST_COPY --output json > output.json
  run jd $TEST_DATA_DIR/expected_plugin_list_json.json output.json
  echo $output
  assert_success
}

@test "plugin list - output table and json (with a missing plugin)" {
  export STEAMPIPE_DISPLAY_WIDTH=100

  # Create a copy of the install directory
  copy_install_directory

  steampipe plugin install hackernews@0.8.0 bitbucket@0.7.1 --progress=false --install-dir $MY_TEST_COPY
  # uninstall a plugin but dont remove the config - to simulate the missing plugin scenario
  steampipe plugin uninstall hackernews@0.8.0 --install-dir $MY_TEST_COPY

  # check table output
  run steampipe plugin list --install-dir $MY_TEST_COPY
  assert_equal "$output" "$(cat $TEST_DATA_DIR/expected_plugin_list_table_with_missing_plugins.txt)"

  # check json output
  steampipe plugin list --install-dir $MY_TEST_COPY --output json > output.json

  run jd $TEST_DATA_DIR/expected_plugin_list_json_with_missing_plugins.json output.json
  echo $output
  assert_success
}

# # TODO: finds other ways to simulate failed plugins

@test "plugin list - output table and json (with a failed plugin)" {
  skip "finds other ways to simulate failed plugins"
  export STEAMPIPE_DISPLAY_WIDTH=100
  
  # Create a copy of the install directory
  copy_install_directory

  steampipe plugin install hackernews@0.8.0 bitbucket@0.7.1 --progress=false --install-dir $MY_TEST_COPY
  # remove the contents of a plugin execuatable to simulate the failed plugin scenario
  cat /dev/null > $MY_TEST_COPY/plugins/hub.steampipe.io/plugins/turbot/hackernews@0.8.0/steampipe-plugin-hackernews.plugin

  # check table output
  run steampipe plugin list --install-dir $MY_TEST_COPY
  echo $output
  assert_equal "$output" "$(cat $TEST_DATA_DIR/expected_plugin_list_table_with_failed_plugins.txt)"

  # check json output
  steampipe plugin list --install-dir $MY_TEST_COPY --output json > output.json
  run jd $TEST_DATA_DIR/expected_plugin_list_json_with_failed_plugins.json output.json
  echo $output
  assert_success
}

@test "verify that installing plugins creates individual version.json files" {
  # Create a copy of the install directory
  copy_install_directory

  run steampipe plugin install net chaos --install-dir $MY_TEST_COPY
  assert_success
  
  vFile1="$MY_TEST_COPY/plugins/hub.steampipe.io/plugins/turbot/net@latest/version.json"
  vFile2="$MY_TEST_COPY/plugins/hub.steampipe.io/plugins/turbot/chaos@latest/version.json"
  
  [ ! -f $vFile1 ] && fail "could not find $vFile1"
  [ -f $vFile2 ] || fail "could not find $vFile2"
  
}

@test "verify that backfilling of individual plugin version.json works" {
  # Create a copy of the install directory
  copy_install_directory

  run steampipe plugin install net chaos --install-dir $MY_TEST_COPY
  assert_success
  
  vFile1="$MY_TEST_COPY/plugins/hub.steampipe.io/plugins/turbot/net@latest/version.json"
  vFile2="$MY_TEST_COPY/plugins/hub.steampipe.io/plugins/turbot/chaos@latest/version.json"
  
  file1Content=$(cat $vFile1)
  file2Content=$(cat $vFile2)
  
  # remove the individual version files
  rm -f $vFile1
  rm -f $vFile2
  
  # run steampipe again so that the plugin version files get backfilled
  run steampipe plugin list --install-dir $MY_TEST_COPY
  
  [ ! -f $vFile1 ] && fail "could not find $vFile1"
  [ ! -f $vFile2 ] && fail "could not find $vFile2"
  echo "$file1Content" > $MY_TEST_COPY/f1.json
  echo "$file2Content" > $MY_TEST_COPY/f2.json
  cat "$vFile1" > $MY_TEST_COPY/v1.json
  cat "$vFile2" > $MY_TEST_COPY/v2.json

  # Compare the json file contents
  run jd "$MY_TEST_COPY/f1.json" "$MY_TEST_COPY/v1.json"
  echo $output
  assert_success

  run jd "$MY_TEST_COPY/f2.json" "$MY_TEST_COPY/v2.json"
  echo $output
  assert_success
}

@test "verify that backfilling of individual plugin version.json works where it is only partially backfilled" {
  # Create a copy of the install directory
  copy_install_directory

  run steampipe plugin install net chaos --install-dir $MY_TEST_COPY
  assert_success
  
  vFile1="$MY_TEST_COPY/plugins/hub.steampipe.io/plugins/turbot/net@latest/version.json"
  vFile2="$MY_TEST_COPY/plugins/hub.steampipe.io/plugins/turbot/chaos@latest/version.json"
  
  file1Content=$(cat $vFile1)
  file2Content=$(cat $vFile2)
  
  # remove one individual version file
  rm -f $vFile1
  
  # run steampipe again so that the plugin version files get backfilled
  run steampipe plugin list --install-dir $MY_TEST_COPY
  
  [ ! -f $vFile1 ] && fail "could not find $vFile1"
  [ ! -f $vFile2 ] && fail "could not find $vFile2"
  
  echo "$file1Content" > $MY_TEST_COPY/f1.json
  echo "$file2Content" > $MY_TEST_COPY/f2.json
  cat "$vFile1" > $MY_TEST_COPY/v1.json
  cat "$vFile2" > $MY_TEST_COPY/v2.json

  # Compare the json file contents
  run jd "$MY_TEST_COPY/f1.json" "$MY_TEST_COPY/v1.json"
  echo $output
  assert_success

  run jd "$MY_TEST_COPY/f2.json" "$MY_TEST_COPY/v2.json"
  echo $output
  assert_success
  
}

@test "verify that global plugin/versions.json is composed from individual version.json files when it is absent" {
  # Create a copy of the install directory
  copy_install_directory

  run steampipe plugin install net chaos --install-dir $MY_TEST_COPY
  assert_success
  
  vFile="$MY_TEST_COPY/plugins/versions.json"
  
  fileContent=$(cat $vFile)
  
  # remove global version file
  rm -f $vFile
  
  # run steampipe again so that the plugin version files get backfilled
  run steampipe plugin list --install-dir $MY_TEST_COPY
  
  ls -la $vFile
  
  [ ! -f $vFile ] && fail "could not find $vFile"
  
  echo "$fileContent" > $MY_TEST_COPY/f.json
  cat "$vFile" > $MY_TEST_COPY/v.json

  # Compare the json file contents
  run jd "$MY_TEST_COPY/f.json" "$MY_TEST_COPY/v.json"
  echo $output
  assert_success

}

@test "verify that global plugin/versions.json is composed from individual version.json files when it is corrupt" {
  # Create a copy of the install directory
  copy_install_directory

  run steampipe plugin install net chaos --install-dir $MY_TEST_COPY
  assert_success
  
  vFile="$MY_TEST_COPY/plugins/versions.json"
  fileContent=$(cat $vFile)
  
  # remove global version file
  echo "badline to corrupt versions.json" >> $vFile
  
  # run steampipe again so that the plugin version files get backfilled
  run steampipe plugin list --install-dir $MY_TEST_COPY
  
  [ ! -f $vFile ] && fail "could not find $vFile"
  
  echo "$fileContent" > $MY_TEST_COPY/f.json
  cat "$vFile" > $MY_TEST_COPY/v.json

  # Compare the json file contents
  run jd "$MY_TEST_COPY/f.json" "$MY_TEST_COPY/v.json"
  echo $output
  assert_success
  
}

@test "verify that composition of global plugin/versions.json works when an individual version.json file is corrupt" {
  # Create a copy of the install directory
  copy_install_directory

  run steampipe plugin install net chaos --install-dir $MY_TEST_COPY
  assert_success
  
  vFile="$MY_TEST_COPY/plugins/versions.json"  
  vFile1="$MY_TEST_COPY/plugins/hub.steampipe.io/plugins/turbot/net@latest/version.json"
  
  # corrupt a version file
  echo "bad line to corrupt" >> $vFile1
  
  # remove global file
  rm -f $vFile
  
  # run steampipe again so that the plugin version files get backfilled
  run steampipe plugin list --install-dir $MY_TEST_COPY

  # verify that global file got created
  [ -f $vFile ] || fail "could not find $vFile"
  
}

@test "verify that plugin installed from registry are marked as 'local' when the modtime of the binary is after the install time" {
  # Create a copy of the install directory
  copy_install_directory

  run steampipe plugin install net chaos --install-dir $MY_TEST_COPY
  assert_success

  # wait for a couple of seconds
  sleep 2

  # touch one of the plugin binaries
  touch $MY_TEST_COPY/plugins/hub.steampipe.io/plugins/turbot/net@latest/steampipe-plugin-net.plugin

  # run steampipe again so that the plugin version files get backfilled
  version=$(steampipe plugin list --install-dir $MY_TEST_COPY --output json | jq '.installed' | jq '. | map(select(.name | contains("net@latest")))' | jq '.[0].version')

  # assert
  assert_equal "$version" '"local"'

}

@test "verify that plugin installed with --skip-config as true, should not have create a default config .spc file in config folder" {
  # Create a copy of the install directory
  copy_install_directory

  run steampipe plugin install aws --skip-config --install-dir $MY_TEST_COPY
  assert_success

  run test -f $MY_TEST_COPY/config/aws.spc
  assert_failure

}

@test "verify that plugin installed with --skip-config as false(default), should have default config .spc file in config folder" {
  # Create a copy of the install directory
  copy_install_directory

  run steampipe plugin install aws --install-dir $MY_TEST_COPY
  assert_success

  run test -f $MY_TEST_COPY/config/aws.spc
  assert_success

}

@test "verify reinstalling a plugin does not overwrite existing plugin config" {
  # check if the default/tweaked config file for a plugin is not deleted after
  # re-installation of a plugin

  # Create a copy of the install directory
  copy_install_directory

  run steampipe plugin install aws --install-dir $MY_TEST_COPY

  run test -f $MY_TEST_COPY/config/aws.spc
  assert_success

  echo '
  connection "aws" {
    plugin = "aws"
    endpoint_url = "http://localhost:4566"
  }
  ' >> $MY_TEST_COPY/config/aws.spc
  cp $MY_TEST_COPY/config/aws.spc config.spc

  run steampipe plugin uninstall aws --install-dir $MY_TEST_COPY

  run steampipe plugin install aws --skip-config --install-dir $MY_TEST_COPY

  run test -f $MY_TEST_COPY/config/aws.spc
  assert_success

  run diff $MY_TEST_COPY/config/aws.spc config.spc
  assert_success

  rm config.spc
}

# net 1.2.0: a plugin image is one manifest for every platform, so this digest holds on Linux and macOS
NET_1_2_0_DIGEST="sha256:4652a1011f1062399a0e88becac8dbbf3a91320c232b8df98df000990e0f1c03"

@test "plugin install by digest" {
  copy_install_directory

  run steampipe plugin install net@$NET_1_2_0_DIGEST --progress=false --install-dir $MY_TEST_COPY
  assert_success

  # the install is recorded under the digest, with the version the image carries
  recorded=$(jq -r '.plugins["hub.steampipe.io/plugins/turbot/net@sha256-'${NET_1_2_0_DIGEST#sha256:}'"].image_digest' $MY_TEST_COPY/plugins/versions.json)
  assert_equal "$recorded" "$NET_1_2_0_DIGEST"

  run steampipe plugin list --install-dir $MY_TEST_COPY
  assert_success
  assert_output --partial "net@sha256-${NET_1_2_0_DIGEST#sha256:}"
  assert_output --partial "1.2.0"
}

@test "plugin install by digest - a connection using the digest queries the plugin" {
  copy_install_directory

  run steampipe plugin install net@$NET_1_2_0_DIGEST --progress=false --install-dir $MY_TEST_COPY
  assert_success

  # the default config the install wrote names the plugin by its digest
  run grep "net@$NET_1_2_0_DIGEST" $MY_TEST_COPY/config/net.spc
  assert_success

  # net_connection to a closed local port answers from the plugin with no network
  run steampipe query "select address, protocol from net.net_connection where address = '127.0.0.1:1' and protocol = 'tcp'" --output csv --install-dir $MY_TEST_COPY
  assert_success
  assert_output --partial "127.0.0.1:1,tcp"
}

@test "plugin install by digest - a digest the registry does not hold fails and names the digest" {
  copy_install_directory
  missing="sha256:0000000000000000000000000000000000000000000000000000000000000000"

  run steampipe plugin install net@$missing --progress=false --install-dir $MY_TEST_COPY
  assert_failure
  assert_output --partial "$missing"
  # nothing was installed
  run jq -r '.plugins | length' $MY_TEST_COPY/plugins/versions.json
  assert_output "0"
}

@test "plugin install by digest - a malformed digest fails and says the expected form" {
  copy_install_directory

  run steampipe plugin install net@sha256:abc --progress=false --install-dir $MY_TEST_COPY
  assert_failure
  assert_output --partial "sha256:<64 lowercase hex digits>"
}

@test "plugin update leaves a plugin pinned by digest as it is" {
  copy_install_directory

  run steampipe plugin install net@$NET_1_2_0_DIGEST --progress=false --install-dir $MY_TEST_COPY
  assert_success
  before=$(cat $MY_TEST_COPY/plugins/versions.json)

  # by name, and with --all: both say it is pinned, neither contacts the update server
  run steampipe plugin update net@$NET_1_2_0_DIGEST --progress=false --install-dir $MY_TEST_COPY
  assert_success
  assert_output --partial "Pinned by digest"
  refute_output --partial "update server"

  run steampipe plugin update --all --progress=false --install-dir $MY_TEST_COPY
  assert_success
  assert_output --partial "Pinned by digest"
  refute_output --partial "update server"

  # still installed, as it was
  assert_equal "$(cat $MY_TEST_COPY/plugins/versions.json)" "$before"
}

# Custom function to create a copy of the install directory
copy_install_directory() {
  MY_TEST_COPY="$BATS_TEST_TMPDIR/install_copy"
  mkdir -p "$MY_TEST_COPY"
  cp -r "$MY_TEST_DIRECTORY/." "$MY_TEST_COPY"
  export MY_TEST_COPY
}

# bats keeps its temporary directories until the run ends; remove each copy as its test
# finishes so the file holds one install copy at a time, not one per test
teardown() {
  rm -rf "$BATS_TEST_TMPDIR/install_copy"
}

function setup_file() {
  export BATS_TEST_TIMEOUT=180
  echo "# setup_file()">&3

  tmpdir="$BATS_FILE_TMPDIR/install"
  mkdir -p "$tmpdir"
  steampipe query "select 1" --install-dir $tmpdir
  # Export the directory path as an environment variable
  export MY_TEST_DIRECTORY=$tmpdir
}

function teardown_file() {
  # list running processes
  ps -ef | grep steampipe

  # check if any processes are running
  num=$(count_steampipe_processes)
  assert_equal $num 0
}
