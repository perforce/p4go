/*******************************************************************************

Copyright (c) 2024, Perforce Software, Inc.  All rights reserved.

Redistribution and use in source and binary forms, with or without
modification, are permitted provided that the following conditions are met:

1.  Redistributions of source code must retain the above copyright
    notice, this list of conditions and the following disclaimer.

2.  Redistributions in binary form must reproduce the above copyright
    notice, this list of conditions and the following disclaimer in the
    documentation and/or other materials provided with the distribution.

THIS SOFTWARE IS PROVIDED BY THE COPYRIGHT HOLDERS AND CONTRIBUTORS "AS IS"
AND ANY EXPRESS OR IMPLIED WARRANTIES, INCLUDING, BUT NOT LIMITED TO, THE
IMPLIED WARRANTIES OF MERCHANTABILITY AND FITNESS FOR A PARTICULAR PURPOSE
ARE DISCLAIMED. IN NO EVENT SHALL PERFORCE SOFTWARE, INC. BE LIABLE FOR ANY
DIRECT, INDIRECT, INCIDENTAL, SPECIAL, EXEMPLARY, OR CONSEQUENTIAL DAMAGES
(INCLUDING, BUT NOT LIMITED TO, PROCUREMENT OF SUBSTITUTE GOODS OR SERVICES;
LOSS OF USE, DATA, OR PROFITS; OR BUSINESS INTERRUPTION) HOWEVER CAUSED AND
ON ANY THEORY OF LIABILITY, WHETHER IN CONTRACT, STRICT LIABILITY, OR TORT
(INCLUDING NEGLIGENCE OR OTHERWISE) ARISING IN ANY WAY OUT OF THE USE OF THIS
SOFTWARE, EVEN IF ADVISED OF THE POSSIBILITY OF SUCH DAMAGE.

*******************************************************************************/

package p4

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"os"
	"os/exec"
	osuser "os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"math/rand"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
)

// Function to check and set environment variable
func setEnv(key, value string) error {
	return os.Setenv(key, value)
}

// Function to get the value of an environment variable
func getEnv(key string) string {
	return os.Getenv(key)
}

// Function to get the operating system name
func getOS() string {
	// You can use runtime.GOOS to check the operating system
	return os.Getenv("GOOS") // This is just an example. You can use runtime.GOOS directly if needed.
}

func isDirEmpty(path string) (bool, error) {
	files, err := filepath.Glob(filepath.Join(path, "*"))
	if err != nil {
		return false, err
	}
	return len(files) == 0, nil
}

func removeDirIfEmpty(path string) error {

	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
	}

	files, err := os.ReadDir(path)
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return os.Remove(path)
	}
	return nil
}

// Add fields to store the Perforce server instance or connection details
type PerforceTestSuite struct {
	suite.Suite
	TotalTests      int
	PassedTests     int
	FailedTestsList []string
	testName        string
	startDir        string
	p4Port          string
	clientRoot      string
	serverRoot      string
	testRoot        string
	suiteRoot       string
	enviroFile      string
	ticketsFile     string
	p4d             string
	noCleanup       bool
	p4api           *P4
}

// InitSuite initializes the suite
func (s *PerforceTestSuite) SetupSuite() {
	// Adding test counter fields
	s.TotalTests = 0
	s.PassedTests = 0
	fmt.Println("Starting test suite...")

	// Define start and root directories
	s.startDir, _ = os.Getwd()
	s.suiteRoot = s.suiteRootPath()

	s.p4d = os.Getenv("P4D_BIN")
	if s.p4d == "" {
		s.p4d = "p4d"
	}
}

// SetupSuite starts a new Perforce server before each test
func (s *PerforceTestSuite) SetupTest() {
	s.TotalTests++
	// Compute paths
	s.testRoot = s.testRootPath()
	s.clientRoot = s.clientRootPath()
	s.serverRoot = s.serverRootPath()
	s.enviroFile = s.enviroFilePath()
	s.ticketsFile = filepath.Join(s.testRoot, "p4tickets")
	s.noCleanup = false

	// Define P4 port (can be dynamic)
	s.p4Port = fmt.Sprintf("rsh:%s %s -i", s.p4d, s.p4dParams())
	// s.T().Logf("p4 port params: %s", s.p4Port)

	// Remove `P4CONFIG` and `P4ENVIRO` from the environment
	os.Unsetenv("P4CONFIG")
	os.Unsetenv("P4ENVIRO")

	// Set the `P4ENVIRO` environment variable
	err := os.Setenv("P4ENVIRO", s.enviroFile)
	s.Require().NoError(err, "Failed to set P4ENVIRO")
	err = os.Setenv("P4TICKETS", s.ticketsFile)
	s.Require().NoError(err, "Failed to set P4TICKETS")

	// Create the workspace directory structure
	s.createWorkspaceTree()

	// Change the current working directory to `clientRoot`
	err = os.Chdir(s.clientRoot)
	s.Require().NoError(err, "Failed to chdir to clientroot")

	// Remove `PWD` from the environment
	os.Unsetenv("PWD")

	s.initClient()
	s.bootstrapSuperUser()
	s.Require().NoError(err, "Failed to initialize client")

}

// TearDownSuite runs after the suite finishes
func (s *PerforceTestSuite) TearDownSuite() {
	s.retryRmRf(s.suiteRoot)
	err := removeDirIfEmpty(s.suiteRoot)
	if err != nil {
		fmt.Printf("Failed to remove testroot directory %s: %v\n", s.testRoot, err)
	}

	fmt.Printf("\nTest suite finished: %d/%d tests passed \n", s.PassedTests, s.TotalTests)
	if len(s.FailedTestsList) > 0 {
		fmt.Println("\nFailed tests: ")
		for n, testName := range s.FailedTestsList {
			fmt.Printf("\t   %d. %s\n", n+1, testName)
		}
	}
	fmt.Println("")
}

func (s *PerforceTestSuite) TearDownTest() {
	// Disconnect and clean up resources
	if s.p4api.Connected() {
		_, err := s.p4api.Disconnect()
		s.Require().NoError(err, "Failed to disconnect from Perforce server")
	}

	// Restore to the initial directory
	err := os.Chdir(s.startDir)
	if err != nil {
		fmt.Printf("Failed to change directory to %s: %v\n", s.startDir, err)
	}

	if !s.noCleanup {
		// Cleanup server root and client root directories
		s.retryRmRf(s.serverRoot)
		s.retryRmRf(s.clientRoot)

		for _, f := range []string{s.enviroFile, s.ticketsFile} {
			if _, err := os.Stat(f); err == nil {
				if err = os.Remove(f); err != nil {
					fmt.Printf("Failed to remove %s: %v\n", f, err)
				}
			}
		}

		// Remove test root and root directory if empty
		err = removeDirIfEmpty(s.serverRoot)
		if err != nil {
			fmt.Printf("Failed to remove server root directory %s: %v\n", s.serverRoot, err)
		}
		err = removeDirIfEmpty(s.testRoot)
		if err != nil {
			fmt.Printf("Failed to remove testroot directory %s: %v\n", s.testRoot, err)
		}
	}
	if !s.T().Failed() {
		s.PassedTests++
	} else {
		s.FailedTestsList = append(s.FailedTestsList, s.testName)
	}
}

func (s *PerforceTestSuite) retryRmRf(path string) {
	for {
		// Remove the path recursively
		err := os.RemoveAll(path)
		if err != nil {
			fmt.Printf("Failed to remove %s: %v\n", path, err)
		}

		// Check if the directory is empty
		empty, err := isDirEmpty(path)
		if err != nil {
			fmt.Printf("Error checking directory %s: %v\n", path, err)
		}
		if empty {
			break
		}

		time.Sleep(100 * time.Millisecond) // Avoid a tight loop
	}
}

func (s *PerforceTestSuite) createWorkspaceTree() {
	s.initClient()

	// Ensure serverRoot exists
	err := os.MkdirAll(s.serverRoot, 0755)
	s.Require().NoError(err, "Failed to create server root directory")

	// Ensure clientRoot exists
	err = os.MkdirAll(s.clientRoot, 0755)
	s.Require().NoError(err, "Failed to create client root directory")

	// Create P4Config and Enviro files
	err = s.createP4ConfigFile()
	s.Require().NoError(err, "Failed to create P4Config file")

	err = s.createEnviroFile()
	s.Require().NoError(err, "Failed to create Enviro file")
}

func (s *PerforceTestSuite) initClient() {
	s.p4api = New()
	assert.NotNil(s.T(), s.p4api, "Failed to create Perforce client")

	_, _ = s.p4api.SetCharset("none")

	// Check for the P4GO_TEST_PORT environment variable
	if port, exists := os.LookupEnv("P4GO_TEST_PORT"); exists {
		s.p4api.SetPort(port)
	} else {
		// Set the default port if P4GO_TEST_PORT isn't set
		s.p4api.SetPort(s.p4Port)
	}
	clientName := strings.ToLower(s.testName)
	s.p4api.SetClient(clientName)

}

const sbdPass = "P4Go!Super1"

// Need to add fetch client function in the source code
func (s *PerforceTestSuite) bootstrapSuperUser() {
	// On p4d 2026.1+ with Secure By Default (SBD), password authentication is
	// enforced from the very first connection. The only unauthenticated operation
	// allowed on a fresh server is p4 passwd (no old password) to set the initial
	// superuser password. Login immediately after so a ticket is cached in the
	// per-test ticket file for all subsequent test connections to use.

	// Use the system user (not env vars). In RSH mode p4d auto-creates this
	// user's record, allowing the initial password to be set without prior auth.
	cur, err := osuser.Current()
	if err != nil {
		s.T().Logf("Note: bootstrapSuperUser get OS user: %v", err)
		return
	}
	superUser := cur.Username

	p4 := New()
	_, _ = p4.SetCharset("none")
	p4.SetPort(s.p4Port)
	p4.SetUser(superUser)
	if _, err := p4.Connect(); err != nil {
		s.T().Logf("Note: bootstrapSuperUser connect: %v", err)
		p4.Close()
		return
	}
	defer p4.Close()
	defer p4.Disconnect()

	// On older p4d the user record must exist before a password can be set.
	// On 2026.1+ SBD this block fails silently (server rejects all commands
	// until password is set) — that is expected and harmless.
	if userSpec, fetchErr := p4.RunFetch("user", superUser); fetchErr == nil {
		_, _ = p4.RunSave("user", userSpec, "-f")
	}

	p4.SetInput(sbdPass, sbdPass)
	if _, err := p4.Run("password"); err != nil {
		// Password may already be set (e.g. leftover db from a prior run).
		// Fall through and attempt login with sbdPass anyway.
		s.T().Logf("Note: bootstrapSuperUser set password (continuing): %v", err)
	}
	p4.SetPassword(sbdPass)
	if _, err := p4.RunLogin(); err != nil {
		s.T().Logf("Note: bootstrapSuperUser login: %v", err)
		return
	}
	s.p4api.SetUser(superUser)
	s.p4api.SetPassword(sbdPass)
}

func (s *PerforceTestSuite) createClient() {
	// s.p4api = New()
	s.p4api.SetPort(s.p4Port)

	if !s.p4api.Connected() {
		ret, err := s.p4api.Connect()
		assert.True(s.T(), ret, "Failed to connect to Perforce server")
		assert.Nil(s.T(), err, "Failed to connect to Perforce server")
	}

	client_specs, err := s.p4api.RunFetch("client")

	if err != nil {
		assert.Fail(s.T(), "failed to fetch client dict")
	}

	client_specs["Root"] = s.clientRoot
	_, err = s.p4api.RunSave("client", client_specs)
	assert.Nil(s.T(), err, "Failed to save client")
}

func (s *PerforceTestSuite) enableUnicode() {
	// Save the current directory
	startDir, err := os.Getwd()
	if err != nil {
		log.Fatalf("Failed to get current directory: %v", err)
	}

	// Change to the server root directory
	if err := os.Chdir(s.serverRoot); err != nil {
		log.Fatalf("Failed to change directory to %s: %v", s.serverRoot, err)
	}

	// Command to enable Unicode
	cmd := exec.Command("p4d", "-C1", "-L", "log", "-vserver=3", "-xi")

	// Run the command and capture the output
	if output, err := cmd.CombinedOutput(); err != nil {
		log.Fatalf("Command failed with error: %v, output: %s", err, output)
	}

	// Change back to the original directory
	if err := os.Chdir(startDir); err != nil {
		log.Fatalf("Failed to change directory back to %s: %v", startDir, err)
	}
}

// Compute the suite root path
func (s *PerforceTestSuite) suiteRootPath() string {
	return filepath.Join(s.startDir, "testroot")
}

// Compute the test root path
func (s *PerforceTestSuite) testRootPath() string {
	s.testName = s.T().Name()
	parts := strings.Split(s.testName, "/")
	if len(parts) > 1 {
		s.testName = parts[len(parts)-1] // Get only the test method name (e.g., TestP4Map02)
	}
	return filepath.Join(s.suiteRoot, s.sanitizeName(s.testName))
}

// Compute the client root path
func (s *PerforceTestSuite) clientRootPath() string {
	return filepath.Join(s.testRoot, "workspace")
}

// Compute the server root path
func (s *PerforceTestSuite) serverRootPath() string {
	return filepath.Join(s.testRoot, "server")
}

// Compute the enviro file path
func (s *PerforceTestSuite) enviroFilePath() string {
	return filepath.Join(s.testRoot, "p4enviro")
}

// Compute the P4D parameters
func (s *PerforceTestSuite) p4dParams() string {
	logParam := s.logParam()
	return fmt.Sprintf("%s -r %s -C1 -J off", logParam, s.serverRoot)
}

// Log parameter for P4D on Windows
func (s *PerforceTestSuite) logParam() string {
	if s.windowsTest() {
		return fmt.Sprintf("-L %s", filepath.Join(s.testRoot, "p4d.log"))
	}
	return ""
}

// Check if the test is running on Windows
func (s *PerforceTestSuite) windowsTest() bool {
	return runtime.GOOS == "windows" || os.Getenv("OS") == "Windows_NT" || os.Getenv("OS") == "MINGW"
}

// Create the P4Config file
func (s *PerforceTestSuite) createP4ConfigFile() error {
	// Check if the P4CONFIG environment variable is set
	p4Config, ok := os.LookupEnv("P4CONFIG")
	if !ok {
		// fmt.Println("P4CONFIG If not set, return without doing anything")
		return nil
	}

	// Build the full path for the P4CONFIG file
	p4ConfigPath := filepath.Join(s.clientRoot, p4Config)

	// Open or create the file and write the P4PORT value to it
	file, err := os.Create(p4ConfigPath)
	if err != nil {
		return fmt.Errorf("failed to create P4CONFIG file: %w", err)
	}
	defer file.Close()

	// Write the P4PORT value to the file
	_, err = file.WriteString(fmt.Sprintf("P4PORT=%s\n", s.p4Port))
	if err != nil {
		return fmt.Errorf("failed to write to P4CONFIG file: %w", err)
	}

	fmt.Println("P4CONFIG file created at:", p4ConfigPath)
	return nil
}

// Create the Enviro file
func (s *PerforceTestSuite) createEnviroFile() error {
	enviro, ok := os.LookupEnv("P4ENVIRO")

	if !ok {
		fmt.Println("P4ENVIRO If not set, return without doing anything")
		return nil
	}

	file, err := os.Create(enviro)
	if err != nil {
		return err
	}
	defer file.Close()

	return nil
}

// Sanitize a name for filesystem use
func (s *PerforceTestSuite) sanitizeName(name string) string {
	return strings.ReplaceAll(name, " ", "_")
}

func (s *PerforceTestSuite) TestInfo() {
	s.p4api.SetPort(s.p4Port)
	ret, err := s.p4api.Connect()
	assert.True(s.T(), ret, "Failed to connect to Perforce server")
	assert.Nil(s.T(), err, "Failed to connect to Perforce server")

	// Check if the client is connected
	connected := s.p4api.Connected()
	assert.True(s.T(), connected, "Connection dropped")

	info, _ := s.p4api.Run("info")
	assert.True(s.T(), len(info) > 0, "Info command failed")
	assert.IsType(s.T(), Dictionary{}, info[0], "P4#run_info didn't return a p4.Dictionary")

	infoDict := info[0].(Dictionary)
	assert.Equal(s.T(), s.serverRoot, infoDict["serverRoot"], "Incorrect server root")

	ret, err = s.p4api.Disconnect()
	assert.True(s.T(), ret, "should disconnect")
	assert.Nil(s.T(), err, "should disconnect")
	s.p4api.Close()
}

func (s *PerforceTestSuite) TestEnvironment() {
	assert.NotNil(s.T(), s.p4api, "Failed to create Perforce client")
	setSupported := !(getOS() == "windows" || getOS() == "darwin" || getOS() == "mingw")

	// Only proceed if environment variable is not already set and OS is supported
	if getEnv("P4DESCRIPTION") == "" && setSupported {
		// Set the environment variable P4DESCRIPTION to 'foo'
		err := setEnv("P4DESCRIPTION", "foo")
		require.NoError(s.T(), err, "Cannot set P4DESCRIPTION in registry")

		// Verify that the environment variable was set to 'foo'
		assert.Equal(s.T(), "foo", getEnv("P4DESCRIPTION"))

		// Clear the environment variable
		err = setEnv("P4DESCRIPTION", "")
		require.NoError(s.T(), err, "Cannot clear P4DESCRIPTION from registry")
	}

	s.p4api.SetUser("tony")
	s.p4api.SetClient("myworkstation")
	s.p4api.SetPort("myserver:1666")
	s.p4api.SetPassword("mypass")
	s.p4api.SetProg("somescript")
	s.p4api.SetVersion("2007.3/12345")

	assert.Equal(s.T(), s.p4api.User(), "tony")
	assert.Equal(s.T(), s.p4api.Client(), "myworkstation")
	assert.Equal(s.T(), s.p4api.Port(), "myserver:1666")
	assert.Equal(s.T(), s.p4api.Password(), "mypass")
	assert.Equal(s.T(), s.p4api.Prog(), "somescript")
	assert.Equal(s.T(), s.p4api.Version(), "2007.3/12345")

	s.p4api.SetEnviroFile("/tmp/enviro_file")
	assert.Equal(s.T(), s.p4api.EnviroFile(), "/tmp/enviro_file")

	assert.Equal(s.T(), s.p4api.EVar("foo"), "")
	s.p4api.SetEVar("foo", "bar")
	assert.Equal(s.T(), s.p4api.EVar("foo"), "bar")

	s.p4api.Close()
}

func (s *PerforceTestSuite) TestClient() {
	assert.NotNil(s.T(), s.p4api, "Failed to create Perforce client")
	if !s.p4api.Connected() {
		_, err := s.p4api.Connect()
		assert.Nil(s.T(), err, "Failed to connect to Perforce server")

	}

	client_specs, err := s.p4api.RunFetch("client")

	if err != nil {
		assert.Fail(s.T(), "failed to get client dict")
	}

	client_specs["Root"] = s.clientRoot
	client_specs["Description"] = "Test client... \n"

	// Add multiline view mappings as an array of strings with comment
	clientName := client_specs["Client"].(string)
	client_specs["View"] = []string{
		"//depot/... //" + clientName + "/...",
		"//depot/... //" + clientName + "/test/... ##comment check",
		"## Newline Comment",
	}

	assert.IsType(s.T(), Dictionary{}, client_specs, "Client wasn't a p4.Dictionary object")
	msg, _ := s.p4api.RunSave("client", client_specs)
	assert.Equal(s.T(), "Client "+client_specs["Client"].(string)+" saved.", msg.String(), "Failed to save client")

	client_specs, err = s.p4api.RunFetch("client", clientName)

	if err != nil {
		assert.Fail(s.T(), "failed to get client dict")
	}

	assert.Equal(s.T(), client_specs["View"].([]string)[0], "//depot/... //"+clientName+"/...", "Client view mapping 1 mismatch")
	assert.Equal(s.T(), client_specs["View"].([]string)[1], "//depot/... //"+clientName+"/test/... ##comment check", "Client view mapping 2 mismatch")
	assert.Equal(s.T(), client_specs["View"].([]string)[2], "## Newline Comment", "Client view mapping 3 mismatch")

	client_specs, err = s.p4api.RunFetch("client", clientName)

	if err != nil {
		assert.Fail(s.T(), "failed to get client dict")
	}

	client_specs2, err := s.p4api.RunFetch("client")

	if err != nil {
		assert.Fail(s.T(), "failed to get client dict")
	}

	assert.IsType(s.T(), Dictionary{}, client_specs2, "Client wasn't a p4.Dictionary object")
	assert.Equal(s.T(), client_specs["Root"], client_specs2["Root"], "Client roots differ")
	assert.Equal(s.T(), client_specs["Description"], client_specs2["Description"], "Client description differ")

	ret, err := s.p4api.Disconnect()
	assert.True(s.T(), ret, "should disconnect")
	assert.Nil(s.T(), err, "should disconnect")
	s.p4api.Close()
}

func (s *PerforceTestSuite) TestFiles() {
	assert.NotNil(s.T(), s.p4api, "Failed to create Perforce client")
	if !s.p4api.Connected() {
		_, err := s.p4api.Connect()
		assert.Nil(s.T(), err, "Failed to connect to Perforce server")
	}

	s.createClient()
	results, err := s.p4api.Run("opened")
	require.NoError(s.T(), err, "Failed to run 'opened'")
	require.Len(s.T(), results, 0, "Shouldn't have any open files")

	// Create the directory "test_files"
	err = os.Mkdir("test_files", 0755)
	if err != nil {
		s.T().Fatalf("Failed to create directory: %v", err)
	}

	// Files to create
	files := []string{"foo", "bar", "baz"}

	// Loop through each file and create it
	for _, fn := range files {
		// Construct the filename path
		filepath := fmt.Sprintf("test_files/%s.txt", fn)

		// Create and write to the file
		err := os.WriteFile(filepath, []byte("This is a test file\n"), 0644)
		if err != nil {
			s.T().Fatalf("Failed to create file %s: %v", filepath, err)
		}

		// Simulate adding the file to Perforce
		_, _ = s.p4api.Run("add", filepath)
	}

	// Check if the files were created and added
	for _, fn := range files {
		filepath := fmt.Sprintf("test_files/%s.txt", fn)
		_, err := os.Stat(filepath)
		assert.False(s.T(), os.IsNotExist(err), fmt.Sprintf("File %s should exist", filepath))
	}

	results, err = s.p4api.Run("opened")
	require.NoError(s.T(), err, "Failed to run 'opened'")
	require.Len(s.T(), results, 3, "Unexpected number of open files")

	change_specs, err := s.p4api.RunFetch("change")

	if err != nil {
		assert.Fail(s.T(), "failed to get change dict")
	}

	assert.IsType(s.T(), Dictionary{}, change_specs, "Change form is not a spec")

	change_specs["Description"] = "Add some test files\n"
	_, err = s.p4api.RunSubmit(change_specs)
	assert.Nil(s.T(), err, "Failed to submit changes")

	// Ensure no files are open and that all files are present
	results, err = s.p4api.Run("opened")
	require.NoError(s.T(), err, "Failed to run 'opened' command")
	require.Len(s.T(), results, 0, "Shouldn't have any open files")
	results, err = s.p4api.Run("files", "test_files/...")
	require.NoError(s.T(), err, "Failed to run 'files' command")
	require.Len(s.T(), results, 3, "Should have 3 files in directory")

	//  Now edit the files, and submit another revision.
	results, err = s.p4api.Run("edit", "test_files/...")
	require.NoError(s.T(), err, "Failed to run 'edit' command")
	require.Len(s.T(), results, 3)
	change_specs, err = s.p4api.RunFetch("change")

	if err != nil {
		assert.Fail(s.T(), "failed to get change dict")
	}

	assert.IsType(s.T(), Dictionary{}, change_specs, "Change form is not a spec")

	change_specs["Description"] = "Editing the test files\n"
	_, err = s.p4api.RunSubmit(change_specs)
	assert.Nil(s.T(), err, "Failed to submit changes")

	results, err = s.p4api.Run("opened")
	require.NoError(s.T(), err, "Failed to run 'opened' command")
	require.Len(s.T(), results, 0, "Shouldn't have any open files")

	// Now delete the test_files
	_, _ = s.p4api.Run("delete", "test_files/...")
	change_specs, err = s.p4api.RunFetch("change")

	if err != nil {
		assert.Fail(s.T(), "failed to get change dict")
	}

	assert.IsType(s.T(), Dictionary{}, change_specs, "Change form is not a spec")

	change_specs["Description"] = "Delete the test files\n"
	_, err = s.p4api.RunSubmit(change_specs)
	assert.Nil(s.T(), err, "Failed to submit changes")

	results, err = s.p4api.Run("opened")
	require.NoError(s.T(), err, "Failed to run 'opened'")
	require.Len(s.T(), results, 0)

	// Now re-add the test_files
	_, _ = s.p4api.Run("sync", "test_files/...#2")
	_, _ = s.p4api.Run("add", "test_files/...")

	change_specs, err = s.p4api.RunFetch("change")

	if err != nil {
		assert.Fail(s.T(), "failed to get change dict")
	}

	assert.IsType(s.T(), Dictionary{}, change_specs, "Change form is not a spec")

	change_specs["Description"] = "Re-add the test files\n"
	_, err = s.p4api.RunSubmit(change_specs)
	assert.Nil(s.T(), err, "Failed to submit changes")

	results, err = s.p4api.Run("opened")
	require.NoError(s.T(), err, "Failed to run 'opened'")
	require.Len(s.T(), results, 0)
	results, err = s.p4api.Run("have")
	require.NoError(s.T(), err, "Failed to run 'have' command")
	require.Len(s.T(), results, 3)

	// Now branch the files
	_, _ = s.p4api.Run("integ", "test_files/...", "test_branch/...")
	change_specs, err = s.p4api.RunFetch("change")

	if err != nil {
		assert.Fail(s.T(), "failed to get change dict")
	}

	assert.IsType(s.T(), Dictionary{}, change_specs, "Change form is not a spec")

	change_specs["Description"] = "Branching the test files\n"
	_, err = s.p4api.RunSubmit(change_specs)
	assert.Nil(s.T(), err, "Failed to submit changes")

	results, err = s.p4api.Run("opened")
	require.NoError(s.T(), err, "Failed to run 'opened' command")
	require.Len(s.T(), results, 0)

	// Now branch them again
	_, _ = s.p4api.Run("integ", "test_files/...", "test_branch2/...")
	change_specs, err = s.p4api.RunFetch("change")

	if err != nil {
		assert.Fail(s.T(), "failed to get change dict")
	}

	assert.IsType(s.T(), change_specs, Dictionary{}, "Change form is not a spec")

	change_specs["Description"] = "Branching the test files again\n"
	_, err = s.p4api.RunSubmit(change_specs)
	assert.Nil(s.T(), err, "Failed to submit changes")
	result, err := s.p4api.Run("opened")
	require.NoError(s.T(), err, "Failed to run 'opened'")
	require.Len(s.T(), result, 0)

	// Now check out 'p4 filelog'

	filelog, _ := s.p4api.RunFilelog("test_files/...")
	require.Len(s.T(), filelog, 3)

	// Test DepotFile, Revisions, and Integrations
	for _, df := range filelog {
		// Test DepotFile attributes
		assert.NotEmpty(s.T(), df.Name, "DepotFile name should not be empty")

		for _, rev := range df.Revisions {
			// Test Revision attributes
			assert.Greater(s.T(), rev.Rev, 0, "Revision number should be greater than 0")
			assert.Greater(s.T(), rev.Change, 0, "Change number should be greater than 0")
			assert.NotEmpty(s.T(), rev.Action, "Action should not be empty")
			assert.NotEmpty(s.T(), rev.Type, "Type should not be empty")
			assert.NotEmpty(s.T(), rev.User, "User should not be empty")
			assert.NotEmpty(s.T(), rev.Client, "Client should not be empty")
			assert.NotEmpty(s.T(), rev.Desc, "Description should not be empty")
			assert.False(s.T(), rev.Time.IsZero(), "Time should not be zero")
			if rev.Digest != "" {
				assert.NotEmpty(s.T(), rev.Digest, "Digest should not be empty")
			}
			if rev.FileSize != "" {
				assert.NotEmpty(s.T(), rev.FileSize, "FileSize should not be empty")
			}

			// Test Integrations
			if len(rev.Integrations) > 0 {
				for _, integ := range rev.Integrations {
					assert.NotEmpty(s.T(), integ.How, "Integration 'How' should not be empty")
					assert.NotEmpty(s.T(), integ.File, "Integration 'File' should not be empty")
					assert.GreaterOrEqual(s.T(), integ.SRev, 0, "Integration 'SRev' should be >= 0")
					assert.GreaterOrEqual(s.T(), integ.ERev, 0, "Integration 'ERev' should be >= 0")
				}
			}
		}
	}

	ret, err := s.p4api.Disconnect()
	assert.True(s.T(), ret, "should disconnect")
	assert.Nil(s.T(), err, "should disconnect")
	s.p4api.Close()
}

type StandardResolveHandler struct {
	s      *PerforceTestSuite
	called bool
}

func (h *StandardResolveHandler) Resolve(md P4MergeData) P4MergeStatus {
	h.called = true
	client := h.s.p4api.Client()
	assert.Equal(h.s.T(), "//"+client+"/test_resolve/foo", md.YourName(), "Unexpected Your name: "+md.YourName())
	assert.Equal(h.s.T(), "//depot/test_resolve/foo#2", md.TheirName(), "Unexpected Their name: "+md.TheirName())
	assert.Equal(h.s.T(), "//depot/test_resolve/foo#1", md.BaseName(), "Unexpected Base name: "+md.BaseName())
	assert.Equal(h.s.T(), 4, int(md.MergeHint()), "Unexpected merge hint: %d", int(md.MergeHint()))
	return md.MergeHint()
}

type ActionResolveHandler struct {
	s      *PerforceTestSuite
	called bool
}

func (h *ActionResolveHandler) Resolve(md P4MergeData) P4MergeStatus {
	h.called = true
	if md.IsActionResolve() == true {
		assert.IsType(h.s.T(), P4MergeData{}, md, "Merge data wasn't a P4MergeData object")
		assert.Empty(h.s.T(), md.YourName(), "Unexpected Your name: "+md.YourName())
		assert.Empty(h.s.T(), md.TheirName(), "Unexpected Their name: "+md.TheirName())
		assert.Empty(h.s.T(), md.BaseName(), "Unexpected Base name: "+md.BaseName())

		assert.Equal(h.s.T(), "ignore", md.YourAction().String(), "Unexpected yours_action: "+md.YourAction().String())
		assert.Equal(h.s.T(), "branch", md.TheirAction().String(), "Unexpected their_action: "+md.TheirAction().String())
		assert.Empty(h.s.T(), md.MergeAction().String(), "Unexpected merge_action: "+md.MergeAction().String())
		assert.Equal(h.s.T(), "Branch resolve", md.ActionType().String(), "Unexpected type: "+md.ActionType().String())
		assert.Equal(h.s.T(), 4, int(md.MergeHint()), "Unexpected merge_hint: %d", int(md.MergeHint()))
		assert.Contains(h.s.T(), md.String(), "P4GoMergeData - Action", "Unexpected merge data string: "+md.String())
		return md.MergeHint()

	} else if md.IsContentResolve() == true {
		assert.Fail(h.s.T(), "Unexpected content resolve scheduled")
	} else {
		assert.Fail(h.s.T(), "Unknown resolve type scheduled")
	}
	return 1
}

type ThirdGenResolveHandler struct {
	s      *PerforceTestSuite
	called bool
}

func (h *ThirdGenResolveHandler) Resolve(md P4MergeData) P4MergeStatus {
	h.called = true
	if md.IsActionResolve() {

		assert.IsType(h.s.T(), P4MergeData{}, md, "Merge data wasn't a P4MergeData object")
		assert.Empty(h.s.T(), md.YourName(), "Unexpected Your name: "+md.YourName())
		assert.Empty(h.s.T(), md.TheirName(), "Unexpected Their name: "+md.TheirName())
		assert.Empty(h.s.T(), md.BaseName(), "Unexpected Base name: "+md.BaseName())

		assert.Equal(h.s.T(), "(text+w)", md.YourAction().String(), "Unexpected yours_action: "+md.YourAction().String())
		assert.Equal(h.s.T(), "(text+x)", md.TheirAction().String(), "Unexpected their_action: "+md.TheirAction().String())
		assert.Contains(h.s.T(), []string{"(text+Dwx)", "(text+wx)"}, md.MergeAction().String(), "Unexpected merge_action: "+md.MergeAction().String())
		assert.Equal(h.s.T(), "Filetype resolve", md.ActionType().String(), "Unexpected type: "+md.ActionType().String())
		assert.Equal(h.s.T(), 2, int(md.MergeHint()), "Unexpected merge_hint: %d", int(md.MergeHint()))

		return md.MergeHint()

	} else if md.IsContentResolve() {
		client := h.s.p4api.Client()
		assert.IsType(h.s.T(), P4MergeData{}, md, "Merge data wasn't a P4MergeData object")
		assert.Equal(h.s.T(), "//"+client+"/test_resolve/bar", md.YourName(), "Unexpected Your name: "+md.YourName())
		assert.Equal(h.s.T(), "//depot/test_resolve/foo#4", md.TheirName(), "Unexpected Their name: "+md.TheirName())
		assert.Equal(h.s.T(), "//depot/test_resolve/foo#3", md.BaseName(), "Unexpected Base name: "+md.BaseName())
		assert.Equal(h.s.T(), 4, int(md.MergeHint()), "Unexpected merge_hint: %d", int(md.MergeHint()))

		// assert.Len(h.s.T(), md.Info(), 2, "Unexpected resolve information: %v", md.Info())
		// res := md.Info()

		assert.Empty(h.s.T(), md.YourAction().String(), "Unexpected yours_action: "+md.YourAction().String())
		assert.Empty(h.s.T(), md.TheirAction().String(), "Unexpected their_action: "+md.TheirAction().String())
		assert.Empty(h.s.T(), md.MergeAction().String(), "Unexpected merge_action: "+md.MergeAction().String())
		assert.Empty(h.s.T(), md.ActionType().String(), "Unexpected type: "+md.ActionType().String())

		return md.MergeHint()

	} else {
		assert.Fail(h.s.T(), "Unknown resolve type scheduled")
	}
	return 1
}

type BinaryResolveHandler struct {
	s      *PerforceTestSuite
	called bool
}

func (h *BinaryResolveHandler) Resolve(md P4MergeData) P4MergeStatus {
	h.called = true
	if md.IsActionResolve() {

		assert.IsType(h.s.T(), P4MergeData{}, md, "Merge data wasn't a P4MergeData object")
		assert.Empty(h.s.T(), md.YourName(), "Unexpected Your name: "+md.YourName())
		assert.Empty(h.s.T(), md.TheirName(), "Unexpected Their name: "+md.TheirName())
		assert.Empty(h.s.T(), md.BaseName(), "Unexpected Base name: "+md.BaseName())

		assert.Equal(h.s.T(), "(binary)", md.YourAction().String(), "Unexpected yours_action: "+md.YourAction().String())
		assert.Equal(h.s.T(), "(binary+x)", md.TheirAction().String(), "Unexpected their_action: "+md.TheirAction().String())
		assert.Empty(h.s.T(), md.MergeAction().String(), "Unexpected merge_action: "+md.MergeAction().String())
		assert.Equal(h.s.T(), "Filetype resolve", md.ActionType().String(), "Unexpected type: "+md.ActionType().String())
		assert.Equal(h.s.T(), 4, int(md.MergeHint()), "Unexpected merge_hint: %d", int(md.MergeHint()))

		return md.MergeHint()

	} else if md.IsContentResolve() {
		// client := h.s.p4api.Client()
		assert.IsType(h.s.T(), P4MergeData{}, md, "Merge data wasn't a P4MergeData object")
		assert.Empty(h.s.T(), md.YourName(), "Unexpected Your name: "+md.YourName())
		assert.Empty(h.s.T(), md.TheirName(), "Unexpected Their name: "+md.TheirName())
		assert.Empty(h.s.T(), md.BaseName(), "Unexpected Base name: "+md.BaseName())
		assert.Empty(h.s.T(), md.BasePath(), "Unexpected Base name: "+md.BasePath())

		relativePath := "test_resolve/tgt.bin"
		// Get the absolute path
		absolutePath, err := filepath.Abs(relativePath)
		if err != nil {
			log.Fatalf("Failed to get absolute path: %v", err)
		}
		assert.Equal(h.s.T(), absolutePath, md.YourPath(), "Unexpected your_path:"+md.YourPath())
		assert.NotEmpty(h.s.T(), md.TheirPath(), "TheirPath not set correctly")
		assert.Equal(h.s.T(), 4, int(md.MergeHint()), "Unexpected merge_hint: %d", int(md.MergeHint()))

		assert.Empty(h.s.T(), md.YourAction().String(), "Unexpected yours_action: "+md.YourAction().String())
		assert.Empty(h.s.T(), md.TheirAction().String(), "Unexpected their_action: "+md.TheirAction().String())
		assert.Empty(h.s.T(), md.MergeAction().String(), "Unexpected merge_action: "+md.MergeAction().String())
		assert.Empty(h.s.T(), md.ActionType().String(), "Unexpected type: "+md.ActionType().String())

		return md.MergeHint()

	} else {
		assert.Fail(h.s.T(), "Unknown resolve type scheduled")
	}
	return 1
}

// contentResolveActionProbe calls the action-resolve accessors from inside a
// content resolve, where P4GoMergeData's actionmerger is NULL.
type contentResolveActionProbe struct {
	s       *PerforceTestSuite
	reached bool
}

func (h *contentResolveActionProbe) Resolve(md P4MergeData) P4MergeStatus {
	if md.IsContentResolve() {
		h.reached = true
		assert.Empty(h.s.T(), md.ActionType().String(), "ActionType on a content resolve should be empty")
		assert.Empty(h.s.T(), md.MergeAction().String(), "MergeAction on a content resolve should be empty")
		assert.Empty(h.s.T(), md.TheirAction().String(), "TheirAction on a content resolve should be empty")
		assert.Empty(h.s.T(), md.YourAction().String(), "YourAction on a content resolve should be empty")
	}
	return md.MergeHint()
}

// TestMergeDataActionAccessorsOnContentResolve pins that the action-resolve
// accessors are safe during an ordinary text conflict. P4GoMergeData returns a
// NULL Error* for all four when actionmerger is NULL, which is the case for
// every content resolve, so an unguarded accessor dereferences NULL in C++.
func (s *PerforceTestSuite) TestMergeDataActionAccessorsOnContentResolve() {
	s.createClient()
	defer s.p4api.Close()

	const fname = "merge_action_probe.txt"
	require.NoError(s.T(), os.WriteFile(fname, []byte("base line\n"), 0644))
	_, err := s.p4api.Run("add", fname)
	require.NoError(s.T(), err, "failed to add the test file")
	_, err = s.p4api.RunSubmit("-d", "merge data probe rev1")
	require.NoError(s.T(), err, "failed to submit rev1")

	_, err = s.p4api.Run("edit", fname)
	require.NoError(s.T(), err, "failed to open the file for edit")
	require.NoError(s.T(), os.WriteFile(fname, []byte("upstream change\n"), 0644))
	_, err = s.p4api.RunSubmit("-d", "merge data probe rev2")
	require.NoError(s.T(), err, "failed to submit rev2")

	_, err = s.p4api.Run("sync", fname+"#1")
	require.NoError(s.T(), err, "failed to sync back to rev 1")
	_, err = s.p4api.Run("edit", fname)
	require.NoError(s.T(), err, "failed to reopen the file for edit")
	require.NoError(s.T(), os.WriteFile(fname, []byte("my local change\n"), 0644))
	_, _ = s.p4api.Run("sync") // schedules the resolve; reports 'must resolve'

	h := &contentResolveActionProbe{s: s}
	s.p4api.SetResolveHandler(h)
	defer s.p4api.SetResolveHandler(nil)
	defer func() { _, _ = s.p4api.Run("revert", "//...") }()
	_, _ = s.p4api.Run("resolve")

	require.True(s.T(), h.reached, "the content resolve never reached the handler")
}

func (s *PerforceTestSuite) TestSetInputBytesPreservesBinaryAttributeBytes() {
	assert.NotNil(s.T(), s.p4api, "Failed to create Perforce client")

	s.createClient()

	const filePath = "binary_input.txt"
	const revision = "//depot/binary_input.txt#1"
	const attributeName = "binary_input"

	err := os.WriteFile(filePath, []byte("binary input test\n"), 0644)
	require.NoError(s.T(), err, "Failed to create binary input test file")
	_, err = s.p4api.Run("add", filePath)
	require.NoError(s.T(), err, "Failed to add binary input test file")
	_, err = s.p4api.RunSubmit("-d", "Add binary input test file")
	require.NoError(s.T(), err, "Failed to submit binary input test file")

	payload := make([]byte, 320*1024)
	for i := range payload {
		payload[i] = byte(i)
	}
	payload[0] = 0x7f
	payload[7] = 0

	require.NoError(s.T(), s.p4api.SetInputBytes(payload), "SetInputBytes rejected a valid payload")
	_, err = s.p4api.Run("attribute", "-f", "-i", "-n", attributeName, revision)
	require.NoError(s.T(), err, "Failed to set binary revision attribute")

	readAttribute := func() []byte {
		results, err := s.p4api.Run("print", "-q", "-T", attributeName, revision)
		require.NoError(s.T(), err, "Failed to read binary revision attribute")
		actual := make([]byte, 0, len(payload))
		for _, result := range results {
			if data, ok := result.(P4Data); ok {
				actual = append(actual, []byte(data)...)
			}
		}
		return actual
	}

	actual := readAttribute()
	require.Equal(s.T(), len(payload), len(actual), "Binary revision attribute length changed")
	if !bytes.Equal(payload, actual) {
		for i := range payload {
			if payload[i] != actual[i] {
				require.Equal(s.T(), payload[i], actual[i], "Binary revision attribute byte changed at offset %d", i)
			}
		}
	}
	require.True(s.T(), bytes.Equal(payload, actual), "Binary revision attribute bytes changed")

	require.NoError(s.T(), s.p4api.SetInputBytes([]byte{}), "SetInputBytes rejected an empty input")
	_, err = s.p4api.Run("attribute", "-f", "-i", "-n", attributeName, revision)
	require.NoError(s.T(), err, "Failed to clear binary revision attribute")
	results, err := s.p4api.Run("print", "-q", "-T", attributeName, revision)
	if err != nil {
		require.Contains(s.T(), err.Error(), "no such attribute", "Failed to inspect cleared binary revision attribute")
	}
	for _, result := range results {
		if data, ok := result.(P4Data); ok {
			require.Empty(s.T(), data, "Empty binary input reused the previous value")
		}
	}
}

func (s *PerforceTestSuite) TestSetInputBytesKeepsVariadicInputsSeparate() {
	assert.NotNil(s.T(), s.p4api, "Failed to create Perforce client")

	s.createClient()

	const user = "binary_input_user"
	userSpec, err := s.p4api.RunFetch("user", user)
	require.NoError(s.T(), err, "Failed to fetch binary input test user")
	_, err = s.p4api.RunSave("user", userSpec, "-f")
	require.NoError(s.T(), err, "Failed to create binary input test user")

	password := []byte("P4Go!Bytes99")
	require.NoError(s.T(), s.p4api.SetInputBytes(password, password), "SetInputBytes rejected valid passwords")
	_, err = s.p4api.Run("passwd", user)
	require.NoError(s.T(), err, "Variadic binary inputs did not satisfy separate password prompts")
	_, err = s.p4api.RunSave("user", userSpec, "-f")
	require.NoError(s.T(), err, "Failed to clear password reset for binary input test user")

	userP4 := New()
	defer userP4.Close()
	_, _ = userP4.SetCharset("none")
	userP4.SetPort(s.p4Port)
	userP4.SetUser(user)
	userP4.SetPassword(string(password))
	_, err = userP4.Connect()
	require.NoError(s.T(), err, "Failed to connect as binary input test user")
	_, err = userP4.RunLogin()
	require.NoError(s.T(), err, "Failed to log in as binary input test user")

	replacement := []byte("P4Go!Next99")
	require.NoError(s.T(), userP4.SetInputBytes(password, []byte{}, replacement, replacement), "SetInputBytes rejected valid inputs")
	_, err = userP4.Run("passwd")
	require.ErrorContains(s.T(), err, "at least 8 characters", "Empty binary input did not retain its queue position")

	require.NoError(s.T(), userP4.SetInputBytes(password, replacement, replacement), "SetInputBytes rejected valid passwords")
	_, err = userP4.Run("passwd")
	require.NoError(s.T(), err, "Binary inputs did not answer password prompts in order")

	userP4.SetInput(string(replacement))
	require.NoError(s.T(), userP4.SetInputBytes(password), "SetInputBytes rejected a valid password")
	require.NoError(s.T(), userP4.SetInputBytes(password), "SetInputBytes rejected a valid password")
	_, err = userP4.Run("passwd")
	require.NoError(s.T(), err, "Input from separate SetInput and SetInputBytes calls was not combined")
}

func (s *PerforceTestSuite) TestSetInputBytesRejectedCallKeepsQueuedInput() {
	assert.NotNil(s.T(), s.p4api, "Failed to create Perforce client")

	s.createClient()

	const filePath = "rejected_input.txt"
	const revision = "//depot/rejected_input.txt#1"
	const attributeName = "rejected_input"

	err := os.WriteFile(filePath, []byte("rejected input test\n"), 0644)
	require.NoError(s.T(), err, "Failed to create rejected input test file")
	_, err = s.p4api.Run("add", filePath)
	require.NoError(s.T(), err, "Failed to add rejected input test file")
	_, err = s.p4api.RunSubmit("-d", "Add rejected input test file")
	require.NoError(s.T(), err, "Failed to submit rejected input test file")

	kept := []byte("kept value")
	require.NoError(s.T(), s.p4api.SetInputBytes(kept), "SetInputBytes rejected a valid input")
	err = s.p4api.SetInputBytes([]byte("replacement"), make([]byte, 0x1FFFFFFF))
	require.ErrorContains(s.T(), err, "input 1", "SetInputBytes accepted an input P4API cannot send")

	_, err = s.p4api.Run("attribute", "-f", "-i", "-n", attributeName, revision)
	require.NoError(s.T(), err, "Failed to set revision attribute")
	results, err := s.p4api.Run("print", "-q", "-T", attributeName, revision)
	require.NoError(s.T(), err, "Failed to read revision attribute")
	actual := []byte{}
	for _, result := range results {
		if data, ok := result.(P4Data); ok {
			actual = append(actual, []byte(data)...)
		}
	}
	require.Equal(s.T(), kept, actual, "Rejected SetInputBytes call replaced previously supplied input")
}

func (s *PerforceTestSuite) submitFileWithAttribute(size int) (string, string) {
	s.createClient()
	s.Require().NoError(os.WriteFile("attr_file.txt", []byte("content\n"), 0644))
	_, err := s.p4api.Run("add", "attr_file.txt")
	s.Require().NoError(err)
	res, err := s.p4api.RunSubmit("-d", "File with an attribute")
	s.Require().NoError(err)
	s.Require().NotEmpty(res)
	change, _ := res[len(res)-1]["submittedChange"].(string)
	s.Require().NotEmpty(change)
	value := strings.Repeat("A", size)
	_, err = s.p4api.Run("attribute", "-f", "-n", "big", "-v", value, "//depot/attr_file.txt")
	s.Require().NoError(err)
	return change, value
}

func (s *PerforceTestSuite) fstatAttribute() string {
	res, err := s.p4api.Run("fstat", "-Oa", "//depot/attr_file.txt")
	s.Require().NoError(err)
	s.Require().Len(res, 1)
	stat, ok := res[0].(Dictionary)
	s.Require().True(ok, "fstat did not return tagged output")
	shown, ok := stat["attr-big"].(string)
	s.Require().True(ok, "fstat -Oa did not return attr-big")
	return shown
}

func (s *PerforceTestSuite) TestFstatLargeAttributeAtDefaultApiLevel() {
	_, value := s.submitFileWithAttribute(2048)
	level, err := s.p4api.ServerLevel()
	s.Require().NoError(err)
	shown := s.fstatAttribute()
	if level >= 63 && s.p4api.ApiLevel() >= 101 {
		s.NotEqual(value, shown, "A large attribute was not replaced by a placeholder")
		s.Contains(shown, "2048", "The placeholder does not give the attribute size")
	} else {
		s.Equal(value, shown, "The large attribute value was not returned")
	}
}

func (s *PerforceTestSuite) TestFstatLargeAttributeAtApiLevel100() {
	_, value := s.submitFileWithAttribute(2048)
	_, err := s.p4api.Disconnect()
	s.Require().NoError(err)
	s.p4api.SetApiLevel(100)
	_, err = s.p4api.Connect()
	s.Require().NoError(err)
	s.Equal(value, s.fstatAttribute(), "API level 100 did not return the full attribute value")
}

func (s *PerforceTestSuite) TestFstatSmallAttributeAtDefaultApiLevel() {
	_, value := s.submitFileWithAttribute(512)
	s.Equal(value, s.fstatAttribute(), "A 512-byte attribute was not returned in full")
}

func (s *PerforceTestSuite) TestDescribeLargeChangeAttribute() {
	s.createClient()
	level, err := s.p4api.ServerLevel()
	s.Require().NoError(err)
	if level < 63 {
		s.T().Skip("change attributes need a 2026.2 server")
	}
	change, _ := s.submitFileWithAttribute(2048)
	value := strings.Repeat("B", 2048)
	_, err = s.p4api.Run("attribute", "-c", change, "-f", "-n", "big", "-v", value)
	s.Require().NoError(err)
	res, err := s.p4api.Run("describe", "-s", "-A", change)
	s.Require().NoError(err)
	s.Require().NotEmpty(res)
	desc, ok := res[0].(Dictionary)
	s.Require().True(ok, "describe did not return tagged output")
	shown, _ := desc["attr-big"].(string)
	s.NotEqual(value, shown, "describe -A showed a large change attribute in full")
	s.Contains(shown, "2048", "The placeholder does not give the attribute size")
	res, err = s.p4api.Run("print", "-q", "-T", "big", "-c", change)
	s.Require().NoError(err)
	var printed []byte
	for _, r := range res {
		if d, ok := r.(P4Data); ok {
			printed = append(printed, []byte(d)...)
		}
	}
	s.Equal(value, string(printed), "print -T -c did not return the full change attribute value")
}

func (s *PerforceTestSuite) TestResolve() {
	// 0 CMS_QUIT - user wants to quit
	// 1 CMS_SKIP - skip the integration record
	// 2 CMS_MERGED - accepted merged theirs and yours
	// 3 CMS_EDIT - accepted edited merge
	// 4 CMS_THEIRS - accepted theirs
	// 5 CMS_YOURS - accepted yours,

	assert.NotNil(s.T(), s.p4api, "Failed to create Perforce client")

	_, err := s.p4api.Connect()
	assert.Nil(s.T(), err, "Failed to connect to Perforce server")
	assert.True(s.T(), s.p4api.Connected(), "Failed to connect to Perforce server")

	s.createClient()
	testDir := "test_resolve"
	err = os.Mkdir(testDir, 0755)
	require.NoError(s.T(), err, "Failed to create directory")

	file := "foo"
	bar := "bar"
	fname := "test_resolve/" + file
	bname := "test_resolve/" + bar

	// Create the file to test resolve
	err = os.WriteFile(fname, []byte("First Line!"), 0644)
	require.NoError(s.T(), err, "Failed to create file")
	_, _ = s.p4api.Run("add", fname)
	results, err := s.p4api.Run("opened")
	require.NoError(s.T(), err, "Failed to run 'opened'")
	require.Len(s.T(), results, 1, "Unexpected number of open files")
	changeSpec, err := s.p4api.RunFetch("change")
	require.NoError(s.T(), err, "Failed to fetch change")
	changeSpec["Description"] = "First resolve submit"
	_, err = s.p4api.RunSubmit(changeSpec)
	require.NoError(s.T(), err, "Failed to submit change")
	openedFiles, err := s.p4api.Run("opened")
	require.NoError(s.T(), err, "Failed to fetch opened files")
	require.Len(s.T(), openedFiles, 0, "Unexpected number of open files")

	// Create a second revision of the file
	_, _ = s.p4api.Run("edit", fname)
	results, err = s.p4api.Run("opened")
	require.NoError(s.T(), err, "Failed to run 'opened'")
	require.Len(s.T(), results, 1, "Unexpected number of open files")
	err = os.WriteFile(fname, []byte("Second Line."), 0644)
	require.NoError(s.T(), err, "Failed to write to file")
	changeSpec, err = s.p4api.RunFetch("change")
	require.NoError(s.T(), err, "Failed to fetch change")
	changeSpec["Description"] = "Second resolve submit"
	_, err = s.p4api.RunSubmit(changeSpec)
	require.NoError(s.T(), err, "Failed to submit change")
	openedFiles, err = s.p4api.Run("opened")
	require.NoError(s.T(), err, "Failed to fetch opened files")
	require.Len(s.T(), openedFiles, 0, "Unexpected number of open files")

	// Now sync to rev #1
	_, _ = s.p4api.Run("sync", fname+"#1")

	// open the file for edit and sync to schedule a resolve
	_, _ = s.p4api.Run("edit", fname)
	op, _ := s.p4api.Run("sync")
	assert.Contains(s.T(), op[1].(P4Message).lines[0].fmt, "must resolve")

	// ...and test a standard resolve
	handler := &StandardResolveHandler{s: s}

	// Call SetResolveHandler with the instance
	s.p4api.SetResolveHandler(handler)
	res, _ := s.p4api.Run("resolve")
	require.Len(s.T(), res, 3, "Unexpected number of resolve messages")
	assert.True(s.T(), handler.called, "StandardResolveHandler.Resolve should have been called")

	changeSpec, err = s.p4api.RunFetch("change")
	require.NoError(s.T(), err, "Failed to fetch change")
	changeSpec["Description"] = "Third resolve submit"
	_, err = s.p4api.RunSubmit(changeSpec)
	// fmt.Println(o)
	require.NoError(s.T(), err, "Failed to submit change")
	results, err = s.p4api.Run("opened")
	require.NoError(s.T(), err, "Failed to run 'opened'")
	require.Len(s.T(), results, 0, "Unexpected number of open files")
	_, _ = s.p4api.Run("revert", "//...")

	level, _ := s.p4api.ServerLevel()
	if level >= 31 {
		//
		// Action resolve test
		//

		// Schedule a branch resolve
		assert.NotPanics(s.T(), func() {
			_, _ = s.p4api.Run("integ", "-Rb", "//depot/test_resolve/foo", "//depot/test_resolve/bar")
		}, "Problem scheduling branch resolve from 'foo' to 'bar'")

		actionResolveCount, _ := s.p4api.Run("resolve", "-n")
		assert.NotEmpty(s.T(), actionResolveCount[0].(Dictionary)["clientFile"], "Unexpected number of resolves scheduled")

		actionHandler := &ActionResolveHandler{s: s}
		s.p4api.SetResolveHandler(actionHandler)
		res, _ := s.p4api.Run("resolve")
		info := res[0].(Dictionary)
		assert.Equal(s.T(), "//depot/test_resolve/foo", info["fromFile"], "Unexpected fromFile in info: "+fmt.Sprintf("%v", info["fromFile"]))
		assert.Equal(s.T(), "branch", info["resolveType"], "Unexpected resolveType in info: "+fmt.Sprintf("%v", info["resolveType"]))
		assert.True(s.T(), actionHandler.called, "ActionResolveHandler.Resolve should have been called")

		changeSpec, err = s.p4api.RunFetch("change")
		require.NoError(s.T(), err, "Failed to fetch change")
		changeSpec["Description"] = "Fourth resolve submit"
		_, err = s.p4api.RunSubmit(changeSpec)
		require.NoError(s.T(), err, "Failed to submit change")
		results, err := s.p4api.Run("opened")
		require.NoError(s.T(), err, "Failed to run 'opened'")
		require.Len(s.T(), results, 0, "Unexpected number of open files")
		haveResults, err := s.p4api.Run("have")
		require.NoError(s.T(), err, "Failed to run 'have'")
		require.Len(s.T(), haveResults, 2, "Unexpected number of resolves scheduled")

		// Schedule a content and filetype resolve
		_, _ = s.p4api.Run("edit", "-t+x", fname)
		err = os.WriteFile(fname, []byte("Third Line."), 0644)
		require.NoError(s.T(), err, "Failed to write to file")
		_, _ = s.p4api.Run("edit", "-t+w", bname)
		results, err = s.p4api.Run("opened")
		require.NoError(s.T(), err, "Failed to run 'opened'")
		require.Len(s.T(), results, 2, "Unexpected number of open files")

		changeSpec, err = s.p4api.RunFetch("change")
		require.NoError(s.T(), err, "Failed to fetch change")
		changeSpec["Description"] = "Fifth resolve submit"
		_, err = s.p4api.RunSubmit(changeSpec)
		require.NoError(s.T(), err, "Failed to submit change")
		results, err = s.p4api.Run("opened")
		require.NoError(s.T(), err, "Failed to run 'opened'")
		require.Len(s.T(), results, 0, "Unexpected number of open files")

		// Force integration with 3rd generation integration engine
		_, _ = s.p4api.Run("integ", "-3", "//depot/"+fname, "//depot/"+bname)
		actionResolveCount, _ = s.p4api.Run("resolve", "-n")
		require.Len(s.T(), actionResolveCount, 2, "Unexpected number of resolves scheduled")

		thandler := &ThirdGenResolveHandler{s: s}
		s.p4api.SetResolveHandler(thandler)
		_, _ = s.p4api.Run("resolve")
		assert.True(s.T(), thandler.called, "ThirdGenResolveHandler.Resolve should have been called")

		changeSpec, err = s.p4api.RunFetch("change")
		require.NoError(s.T(), err, "Failed to fetch change")
		changeSpec["Description"] = "Sixth resolve submit"
		_, err = s.p4api.RunSubmit(changeSpec)
		require.NoError(s.T(), err, "Failed to submit change")
		results, err = s.p4api.Run("opened")
		require.NoError(s.T(), err, "Failed to run 'opened'")
		require.Len(s.T(), results, 0, "Unexpected number of open files")

		//
		// Test binary resolves
		//

		srcbin := "src.bin"
		tgtbin := "tgt.bin"
		srcname := filepath.Join(testDir, srcbin)
		tgtname := filepath.Join(testDir, tgtbin)
		srcname = strings.ReplaceAll(srcname, "\\", "/")
		tgtname = strings.ReplaceAll(tgtname, "\\", "/")

		err = os.WriteFile(srcname, []byte("First line in binary file!"), 0644)
		require.NoError(s.T(), err, "Failed to write to file")
		_, _ = s.p4api.Run("add", "-t", "binary", srcname)

		changeSpec, err = s.p4api.RunFetch("change")
		require.NoError(s.T(), err, "Failed to fetch change")
		changeSpec["Description"] = "First binary resolve submit"
		_, err = s.p4api.RunSubmit(changeSpec)
		require.NoError(s.T(), err, "Failed to submit change")
		results, err = s.p4api.Run("opened")
		require.NoError(s.T(), err, "Failed to run 'opened'")
		require.Len(s.T(), results, 0, "Unexpected number of open files")

		// Branch the binary file
		assert.NotPanics(s.T(), func() {
			_, _ = s.p4api.Run("integ", "//depot/"+srcname, "//depot/"+tgtname)
		}, "Problem scheduling branch resolve from 'src.bin' to 'tgt.bin")

		changeSpec, err = s.p4api.RunFetch("change")
		require.NoError(s.T(), err, "Failed to fetch change")
		changeSpec["Description"] = "Second binary resolve submit"
		_, err = s.p4api.RunSubmit(changeSpec)
		require.NoError(s.T(), err, "Failed to submit change")
		results, err = s.p4api.Run("opened")
		require.NoError(s.T(), err, "Failed to run 'opened'")
		require.Len(s.T(), results, 0, "Unexpected number of open files")

		// Edit the binary file
		_, _ = s.p4api.Run("edit", "-t", "+x", srcname)
		err = os.WriteFile(srcname, []byte("Second line in binary file!"), 0644)
		require.NoError(s.T(), err, "Failed to write to file")
		results, err = s.p4api.Run("opened")
		require.NoError(s.T(), err, "Failed to run 'opened'")
		assert.Len(s.T(), results, 1, "Unexpected number of open files")

		changeSpec, err = s.p4api.RunFetch("change")
		require.NoError(s.T(), err, "Failed to fetch change")
		changeSpec["Description"] = "Third binary resolve submit"
		_, err = s.p4api.RunSubmit(changeSpec)
		require.NoError(s.T(), err, "Failed to submit change")
		results, err = s.p4api.Run("opened")
		require.NoError(s.T(), err, "Failed to run 'opened'")
		require.Len(s.T(), results, 0, "Unexpected number of open files")

		// Integrate the binary file
		assert.NotPanics(s.T(), func() {
			level, _ := s.p4api.ServerLevel()
			if level >= 31 {
				_, _ = s.p4api.Run("integ", "-3", "//depot/"+srcname, "//depot/"+tgtname)
			} else {
				_, _ = s.p4api.Run("integ", "//depot/"+srcname, "//depot/"+tgtname)
			}
		}, "Problem integrating from 'src.bin' to 'tgt.bin")

		results, err = s.p4api.Run("opened")
		require.NoError(s.T(), err, "Failed to run 'opened'")
		assert.Len(s.T(), results, 1, "Unexpected number of open files")
		level, _ := s.p4api.ServerLevel()
		if level >= 31 {
			results, err := s.p4api.Run("resolve", "-n")
			require.NoError(s.T(), err, "Failed to run 'resolve -n'")
			assert.Len(s.T(), results, 2, "Unexpected number of resolves scheduled")
		} else {
			results, err := s.p4api.Run("resolve", "-n")
			require.NoError(s.T(), err, "Failed to run 'resolve -n'")
			assert.Len(s.T(), results, 1, "Unexpected number of resolves scheduled")
		}

		bhandler := &BinaryResolveHandler{s: s}
		s.p4api.SetResolveHandler(bhandler)
		_, _ = s.p4api.Run("resolve")
		assert.True(s.T(), bhandler.called, "BinaryResolveHandler.Resolve should have been called")

		changeSpec, err = s.p4api.RunFetch("change")
		require.NoError(s.T(), err, "Failed to fetch change")
		changeSpec["Description"] = "Final binary resolve submit"
		_, err = s.p4api.RunSubmit(changeSpec)
		require.NoError(s.T(), err, "Failed to submit change")
		results, err = s.p4api.Run("opened")
		require.NoError(s.T(), err, "Failed to run 'opened'")
		require.Len(s.T(), results, 0, "Unexpected number of open files")

	}

	results, _ = s.p4api.Run("opened")
	if len(results) > 0 {
		_, _ = s.p4api.Run("revert", "//...")
	}

	ret, err := s.p4api.Disconnect()
	assert.True(s.T(), ret, "should disconnect")
	assert.Nil(s.T(), err, "should disconnect")
	s.p4api.Close()
}

func (s *PerforceTestSuite) TestPassword() {
	assert.NotNil(s.T(), s.p4api, "Failed to create Perforce client")
	_, err := s.p4api.Connect()
	assert.Nil(s.T(), err, "Failed to connect to Perforce server")
	assert.True(s.T(), s.p4api.Connected(), "Failed to connect to Perforce server")

	ticketFile := s.clientRoot + "/.p4tickets"
	s.p4api.SetTicketFile(ticketFile)
	assert.Equal(s.T(), s.p4api.TicketFile(), ticketFile, "Ticket file not set correctly")
	_, err = s.p4api.Run("tickets")
	assert.Nil(s.T(), err, "Failed to run 'tickets' command")

	if !s.p4api.Connected() {
		_, err := s.p4api.Connect()
		assert.Nil(s.T(), err, "Failed to connect to Perforce server")
	}

	// Ticket file was swapped to an empty file; re-login so authenticated commands work.
	_, err = s.p4api.RunLogin()
	assert.Nil(s.T(), err, "Failed to re-login after ticket file swap")

	const testPass = "P4Go!Test99"

	// Create users and set initial passwords as superuser (security=4 requires strong passwords).
	userSpecs, _ := s.p4api.RunFetch("user", "test_user")
	_, err = s.p4api.RunSave("user", userSpecs, "-f")
	assert.Nil(s.T(), err, "Failed to create test_user")
	s.p4api.SetInput(testPass, testPass)
	_, err = s.p4api.Run("passwd", "test_user")
	assert.Nil(s.T(), err, "Failed to set initial password for test_user")
	_, err = s.p4api.RunSave("user", userSpecs, "-f")
	assert.Nil(s.T(), err, "Failed to clear password-reset flag for test_user")

	fooBarSpecs, _ := s.p4api.RunFetch("user", "foo:bar")
	_, err = s.p4api.RunSave("user", fooBarSpecs, "-f")
	assert.Nil(s.T(), err, "Failed to create foo:bar user")
	s.p4api.SetInput(testPass, testPass)
	_, err = s.p4api.Run("passwd", "foo:bar")
	assert.Nil(s.T(), err, "Failed to set initial password for foo:bar")
	_, err = s.p4api.RunSave("user", fooBarSpecs, "-f")
	assert.Nil(s.T(), err, "Failed to clear password-reset flag for foo:bar")

	s.p4api.SetUser("test_user")
	s.p4api.SetPassword(testPass)
	assert.Equal(s.T(), s.p4api.Password(), testPass, "Password not set correctly")
	res, _ := s.p4api.RunLogin()
	assert.IsType(s.T(), Dictionary{}, res, "Login failed")
	userSpecs, _ = s.p4api.RunFetch("user", "test_user")
	msg, err := s.p4api.RunPassword(testPass, testPass+"b")
	require.NoError(s.T(), err, "RunPassword should succeed")
	assert.Equal(s.T(), "Password updated.", msg.String(), "Password not updated")

	oldUser := userSpecs["User"]

	// Ensure that ticket file is correctly parsed for user names that contain a ':'.
	s.p4api.SetUser("foo:bar")
	s.p4api.SetPassword(testPass)
	assert.Equal(s.T(), s.p4api.Password(), testPass, "Password not set correctly")
	res, _ = s.p4api.RunLogin()
	assert.IsType(s.T(), Dictionary{}, res, "Login failed")
	_, err = s.p4api.RunSave("user", fooBarSpecs)
	assert.Nil(s.T(), err, "Failed to save user spec")
	msg, err = s.p4api.RunPassword(testPass, testPass+"b")
	require.NoError(s.T(), err, "RunPassword should succeed")
	assert.Equal(s.T(), "Password updated.", msg.String(), "Password not updated")

	_, err = os.Stat(s.p4api.TicketFile())
	require.False(s.T(), os.IsNotExist(err), "Ticket file not created")

	s.p4api.SetUser(oldUser.(string))

	allticket, _ := s.p4api.RunTickets()
	require.Len(s.T(), allticket, 3, "Unexpected number of tickets found.")

	for _, ticket := range allticket {
		assert.IsType(s.T(), map[string]string{}, ticket, "Ticket entry is not a map object")
		assert.NotNil(s.T(), ticket["Host"], "Host field not set in ticket.")
		assert.NotNil(s.T(), ticket["User"], "User field not set in ticket.")
		assert.NotNil(s.T(), ticket["Ticket"], "Ticket field not set in ticket.")
	}

	ret, err := s.p4api.Disconnect()
	assert.True(s.T(), ret, "should disconnect")
	assert.Nil(s.T(), err, "should disconnect")
	s.p4api.Close()
}

func (s *PerforceTestSuite) TestTicketsFileIsPerTest() {
	s.Equal(s.ticketsFile, os.Getenv("P4TICKETS"))
	s.Equal(s.ticketsFile, s.p4api.TicketFile())
	data, err := os.ReadFile(s.ticketsFile)
	s.Require().NoError(err)
	s.Contains(strings.ToLower(string(data)), "="+strings.ToLower(s.p4api.User())+":")
}

func (s *PerforceTestSuite) TestRunLoginTwice() {
	_, err := s.p4api.Connect()
	s.Require().NoError(err)
	_, err = s.p4api.RunLogin()
	s.Require().NoError(err)
	res, err := s.p4api.RunLogin()
	s.Require().NoError(err)
	s.Equal(s.p4api.User(), res["User"])
}

func (s *PerforceTestSuite) TestPasswordIsTheTicketAfterLogin() {
	_, err := s.p4api.Connect()
	s.Require().NoError(err)
	_, err = s.p4api.RunLogin()
	s.Require().NoError(err)
	ticket := s.p4api.Password()
	s.NotEmpty(ticket)
	s.NotEqual(sbdPass, ticket)
	data, err := os.ReadFile(s.p4api.TicketFile())
	s.Require().NoError(err)
	s.Contains(string(data), ":"+ticket)
}

func (s *PerforceTestSuite) logoutAllFromOtherConnection() {
	other := New()
	defer other.Close()
	_, _ = other.SetCharset("none")
	other.SetPort(s.p4api.Port())
	other.SetUser(s.p4api.User())
	other.SetPassword(sbdPass)
	other.SetTicketFile(filepath.Join(s.serverRoot, "other.tickets"))
	_, err := other.Connect()
	s.Require().NoError(err)
	defer other.Disconnect()
	_, err = other.RunLogin()
	s.Require().NoError(err)
	_, err = other.Run("logout", "-a")
	s.Require().NoError(err)
}

func (s *PerforceTestSuite) TestRunLoginAfterTicketInvalidated() {
	_, err := s.p4api.Connect()
	s.Require().NoError(err)
	_, err = s.p4api.RunLogin()
	s.Require().NoError(err)

	s.logoutAllFromOtherConnection()

	_, err = s.p4api.Run("users")
	s.Require().Error(err)

	s.p4api.SetPassword(sbdPass)
	res, err := s.p4api.RunLogin()
	s.Require().NoError(err)
	s.Equal(s.p4api.User(), res["User"])
}

func (s *PerforceTestSuite) TestRunLoginWithP4PASSWDOnly() {
	_, err := s.p4api.Connect()
	s.Require().NoError(err)
	_, err = s.p4api.RunLogin()
	s.Require().NoError(err)
	s.logoutAllFromOtherConnection()

	s.T().Setenv("P4PASSWD", sbdPass)
	p4 := New()
	defer p4.Close()
	_, _ = p4.SetCharset("none")
	p4.SetPort(s.p4api.Port())
	p4.SetUser(s.p4api.User())
	p4.SetTicketFile(s.p4api.TicketFile())
	_, err = p4.Connect()
	s.Require().NoError(err)
	defer p4.Disconnect()
	_, err = p4.Run("users")
	s.Require().Error(err)
	res, err := p4.RunLogin()
	s.Require().NoError(err)
	s.Equal(p4.User(), res["User"])
}

func (s *PerforceTestSuite) TestBuiltInSpecsHave262Fields() {
	p := New()
	defer p.Close()
	group := Dictionary{"Group": "g", "MaxResults": "unset", "MaxScanRows": "unset", "MaxLockTime": "unset",
		"MaxOpenFiles": "unset", "MaxMemory": "unset", "MaxCost": "100", "CostThreshold": "50", "MaxCommands": "7",
		"Timeout": "43200", "PasswordTimeout": "unset", "Users": []string{"u"}}
	form, err := p.FormatSpec("group", group)
	s.Require().NoError(err)
	parsed, err := p.ParseSpec("group", form)
	s.Require().NoError(err)
	s.Equal("100", parsed["MaxCost"])
	s.Equal("50", parsed["CostThreshold"])
	s.Equal("7", parsed["MaxCommands"])

	user := Dictionary{"User": "u", "Email": "u@h", "FullName": "U", "AuthMethod": "idp"}
	form, err = p.FormatSpec("user", user)
	s.Require().NoError(err)
	parsed, err = p.ParseSpec("user", form)
	s.Require().NoError(err)
	s.Equal("idp", parsed["AuthMethod"])
}

func (s *PerforceTestSuite) submitTextFiles(dir string, n int) {
	if !s.p4api.Connected() {
		_, err := s.p4api.Connect()
		s.Require().NoError(err)
	}
	s.createClient()
	s.Require().NoError(os.MkdirAll(dir, 0755))
	for i := 0; i < n; i++ {
		s.Require().NoError(os.WriteFile(fmt.Sprintf("%s/f%03d.txt", dir, i), []byte(fmt.Sprintf("line %d\n", i)), 0644))
	}
	_, err := s.p4api.Run("add", dir+"/...")
	s.Require().NoError(err)
	_, err = s.p4api.RunSubmit("-d", "add "+dir)
	s.Require().NoError(err)
}

func (s *PerforceTestSuite) scheduleContentResolve() string {
	s.submitTextFiles("res", 1)
	f := "res/f000.txt"
	_, err := s.p4api.Run("edit", f)
	s.Require().NoError(err)
	s.Require().NoError(os.WriteFile(f, []byte("rev2\n"), 0644))
	_, err = s.p4api.RunSubmit("-d", "rev2")
	s.Require().NoError(err)
	_, err = s.p4api.Run("sync", f+"#1")
	s.Require().NoError(err)
	_, err = s.p4api.Run("edit", f)
	s.Require().NoError(err)
	s.Require().NoError(os.WriteFile(f, []byte("local edit\n"), 0644))
	_, err = s.p4api.Run("sync", f)
	s.Require().NoError(err)
	res, err := s.p4api.Run("resolve", "-n")
	s.Require().NoError(err)
	s.Require().Len(res, 1)
	return f
}

type duringCommandHandler struct {
	NewOutputHandler
	p          *P4
	disconnect error
	connect    error
	calls      int
}

func (h *duringCommandHandler) HandleStat(d Dictionary) P4OutputHandlerResult {
	h.calls++
	if h.calls == 1 {
		_, h.disconnect = h.p.Disconnect()
		_, h.connect = h.p.Connect()
	}
	return P4OUTPUTHANDLER_REPORT
}

func (s *PerforceTestSuite) TestConnectAndDisconnectRefusedInOutputHandler() {
	s.submitTextFiles("many", 50)
	h := &duringCommandHandler{p: s.p4api}
	s.p4api.SetHandler(h)
	res, err := s.p4api.Run("files", "//...")
	s.p4api.SetHandler(nil)
	s.Require().NoError(err)
	s.Require().Error(h.disconnect)
	s.Contains(h.disconnect.Error(), "Can't disconnect while a command is running.")
	s.Require().Error(h.connect)
	s.Contains(h.connect.Error(), "Can't connect while a command is running.")
	s.Equal(50, h.calls)
	s.Len(res, 50)
	s.True(s.p4api.Connected())
	_, err = s.p4api.Run("info")
	s.NoError(err)
}

type disconnectingKeepAlive struct {
	p          *P4
	disconnect error
	calls      int
}

func (k *disconnectingKeepAlive) IsAlive() bool {
	k.calls++
	if k.calls == 1 {
		_, k.disconnect = k.p.Disconnect()
	}
	return true
}

func (s *PerforceTestSuite) TestDisconnectRefusedInKeepAlive() {
	s.submitTextFiles("many", 50)
	k := &disconnectingKeepAlive{p: s.p4api}
	s.p4api.SetBreak(k)
	res, err := s.p4api.Run("files", "//...")
	s.p4api.SetBreak(nil)
	s.Require().NoError(err)
	s.Require().Positive(k.calls)
	s.Require().Error(k.disconnect)
	s.Contains(k.disconnect.Error(), "Can't disconnect while a command is running.")
	s.Len(res, 50)
	s.True(s.p4api.Connected())
}

type disconnectingResolver struct {
	p          *P4
	disconnect error
}

func (r *disconnectingResolver) Resolve(md P4MergeData) P4MergeStatus {
	_, r.disconnect = r.p.Disconnect()
	return P4MD_YOURS
}

func (s *PerforceTestSuite) TestDisconnectRefusedInResolveHandler() {
	s.scheduleContentResolve()
	r := &disconnectingResolver{p: s.p4api}
	s.p4api.SetResolveHandler(r)
	_, err := s.p4api.Run("resolve")
	s.p4api.SetResolveHandler(nil)
	s.Require().NoError(err)
	s.Require().Error(r.disconnect)
	s.Contains(r.disconnect.Error(), "Can't disconnect while a command is running.")
	s.True(s.p4api.Connected())
	res, _ := s.p4api.Run("resolve", "-n")
	for _, r := range res {
		_, isDict := r.(Dictionary)
		s.False(isDict, "file still needs resolving: %v", r)
	}
}

type panickingStatHandler struct {
	NewOutputHandler
	calls int
}

func (h *panickingStatHandler) HandleStat(d Dictionary) P4OutputHandlerResult {
	h.calls++
	panic("handler failure")
}

func (s *PerforceTestSuite) runRecovered(f func()) (recovered interface{}) {
	defer func() { recovered = recover() }()
	f()
	return nil
}

func (s *PerforceTestSuite) TestPanicInOutputHandlerIsRaisedAfterTheCommand() {
	s.submitTextFiles("many", 20)
	p, stop := s.connectOverTCP()
	defer stop()
	h := &panickingStatHandler{}
	p.SetHandler(h)
	r := s.runRecovered(func() { _, _ = p.Run("files", "//...") })
	p.SetHandler(nil)
	s.Equal("handler failure", r)
	s.Equal(1, h.calls)
	s.requireReconnectedAfterCancel(p, "a panicking output handler")
	res, err := p.Run("files", "//...")
	s.Require().NoError(err)
	s.Len(res, 20)
}

type panickingResolver struct{ calls int }

func (r *panickingResolver) Resolve(md P4MergeData) P4MergeStatus {
	r.calls++
	panic("resolver failure")
}

func (s *PerforceTestSuite) TestPanicInResolveHandlerIsRaisedAfterTheCommand() {
	f := s.scheduleContentResolve()
	r := &panickingResolver{}
	s.p4api.SetResolveHandler(r)
	rec := s.runRecovered(func() { _, _ = s.p4api.Run("resolve") })
	s.p4api.SetResolveHandler(nil)
	s.Equal("resolver failure", rec)
	s.Equal(1, r.calls)
	res, err := s.p4api.Run("resolve", "-n")
	s.Require().NoError(err)
	s.Len(res, 1)
	data, err := os.ReadFile(f)
	s.Require().NoError(err)
	s.Equal("local edit\n", strings.ReplaceAll(string(data), "\r\n", "\n"))
}

type panickingProgress struct {
	inits int
	other int
}

func (pr *panickingProgress) Init(t int) {
	pr.inits++
	panic("progress failure")
}
func (pr *panickingProgress) Description(d string, u int) { pr.other++ }
func (pr *panickingProgress) Total(t int64)               { pr.other++ }
func (pr *panickingProgress) Update(pos int64)            { pr.other++ }
func (pr *panickingProgress) Done(fail bool)              { pr.other++ }

func (s *PerforceTestSuite) TestPanicInProgressIsRaisedAfterTheCommand() {
	s.submitTextFiles("many", 20)
	p, stop := s.connectOverTCP()
	defer stop()
	p.SetClient(s.p4api.Client())
	_, err := p.Run("edit", "many/...")
	s.Require().NoError(err)
	for i := 0; i < 20; i++ {
		s.Require().NoError(os.WriteFile(fmt.Sprintf("many/f%03d.txt", i), []byte(strings.Repeat("*", 4096)), 0644))
	}
	before, err := p.Run("changes", "-s", "submitted")
	s.Require().NoError(err)
	pr := &panickingProgress{}
	p.SetProgress(pr)
	rec := s.runRecovered(func() { _, _ = p.RunSubmit("-d", "progress panic") })
	p.SetProgress(nil)
	s.Equal("progress failure", rec)
	s.Equal(1, pr.inits)
	s.Zero(pr.other)
	s.requireReconnectedAfterCancel(p, "a panicking progress callback")
	after, err := p.Run("changes", "-s", "submitted")
	s.Require().NoError(err)
	s.Len(after, len(before))
}

type keepMergeData struct {
	md       P4MergeData
	yourName string
}

func (r *keepMergeData) Resolve(md P4MergeData) P4MergeStatus {
	r.md = md
	r.yourName = md.YourName()
	return P4MD_YOURS
}

func (s *PerforceTestSuite) TestMergeDataIsEmptyAfterTheResolve() {
	s.scheduleContentResolve()
	r := &keepMergeData{}
	s.p4api.SetResolveHandler(r)
	_, err := s.p4api.Run("resolve")
	s.p4api.SetResolveHandler(nil)
	s.Require().NoError(err)
	s.Contains(r.yourName, "res/f000.txt")
	for i := 0; i < 3; i++ {
		_, _ = s.p4api.Run("files", "//...")
	}
	s.Empty(r.md.YourName())
	s.Empty(r.md.TheirName())
	s.Empty(r.md.BaseName())
	s.Empty(r.md.YourPath())
	s.Empty(r.md.TheirPath())
	s.Empty(r.md.BasePath())
	s.Empty(r.md.ResultPath())
	s.Empty(r.md.String())
	s.Equal(P4MD_SKIP, r.md.MergeHint())
	s.False(r.md.RunMerge())
	s.False(r.md.IsContentResolve())
	s.False(r.md.IsActionResolve())
	s.Empty(r.md.ActionType().String())
	s.Empty(r.md.MergeAction().String())
	s.Empty(r.md.TheirAction().String())
	s.Empty(r.md.YourAction().String())
	var zero P4MergeData
	s.Empty(zero.YourName())
}

type replyResolver struct{ reply P4MergeStatus }

func (r *replyResolver) Resolve(md P4MergeData) P4MergeStatus { return r.reply }

func (s *PerforceTestSuite) TestInvalidResolveReplyWarnsAndSkips() {
	f := s.scheduleContentResolve()
	s.p4api.SetResolveHandler(&replyResolver{reply: P4MergeStatus(42)})
	res, err := s.p4api.Run("resolve")
	s.p4api.SetResolveHandler(nil)
	s.Require().NoError(err)
	found := false
	for _, r := range res {
		if m, ok := r.(P4Message); ok && strings.Contains(m.String(), "[P4::Resolve] Illegal response : '42', skipping resolve") {
			found = true
			s.Equal(P4MESSAGE_WARN, m.Severity())
		}
	}
	s.True(found, "no illegal-response warning in %v", res)
	res, err = s.p4api.Run("resolve", "-n")
	s.Require().NoError(err)
	s.Len(res, 1)
	data, err := os.ReadFile(f)
	s.Require().NoError(err)
	s.Equal("local edit\n", strings.ReplaceAll(string(data), "\r\n", "\n"))
}

func (s *PerforceTestSuite) TestFormatSpecRejectsValuesItCannotWrite() {
	s.submitTextFiles("spec", 1)
	client, err := s.p4api.RunFetch("client")
	s.Require().NoError(err)
	view := client["View"]

	blob, err := json.Marshal(client)
	s.Require().NoError(err)
	restored := Dictionary{}
	s.Require().NoError(json.Unmarshal(blob, &restored))
	_, err = s.p4api.FormatSpec("client", restored)
	s.Require().Error(err)
	s.Contains(err.Error(), `"View"`)
	_, err = s.p4api.RunSave("client", restored)
	s.Require().Error(err)
	after, err := s.p4api.RunFetch("client")
	s.Require().NoError(err)
	s.Equal(view, after["View"])

	change, err := s.p4api.RunFetch("change")
	s.Require().NoError(err)
	change["Description"] = 1234
	_, err = s.p4api.FormatSpec("change", change)
	s.Require().Error(err)

	name := s.p4api.Client()
	base := Dictionary{"Client": name, "Root": s.clientRoot, "Owner": s.p4api.User(), "Description": "numbered\n"}
	withBytes := Dictionary{"View0": "//depot/a/... //" + name + "/a/...", "View1": []byte("-//depot/a/x/... //" + name + "/a/x/...")}
	withGap := Dictionary{"View0": "//depot/a/... //" + name + "/a/...", "View2": "-//depot/a/x/... //" + name + "/a/x/..."}
	for _, extra := range []Dictionary{withBytes, withGap} {
		d := Dictionary{}
		for k, v := range base {
			d[k] = v
		}
		for k, v := range extra {
			d[k] = v
		}
		_, err = s.p4api.FormatSpec("client", d)
		s.Error(err)
	}
	withNUL := Dictionary{"View0": "//depot/a/... //" + name + "/a/...", "View1": "-//depot/a/x/...\x00 //" + name + "/a/x/..."}
	for _, extra := range []Dictionary{withNUL, {"Description": "keep\x00 lost"}} {
		d := Dictionary{}
		for k, v := range base {
			d[k] = v
		}
		for k, v := range extra {
			d[k] = v
		}
		_, err = s.p4api.FormatSpec("client", d)
		s.Error(err)
	}
	ok := Dictionary{"View0": "//depot/a/... //" + name + "/a/...", "View1": "-//depot/a/x/... //" + name + "/a/x/..."}
	for k, v := range base {
		ok[k] = v
	}
	form, err := s.p4api.FormatSpec("client", ok)
	s.Require().NoError(err)
	s.Contains(form, "-//depot/a/x/...")
}

func (s *PerforceTestSuite) TestRunSubmitArgumentTypes() {
	s.submitTextFiles("sub", 1)
	_, err := s.p4api.Run("edit", "sub/f000.txt")
	s.Require().NoError(err)

	_, err = s.p4api.RunSubmit("-d", "float", 1.5)
	s.Require().Error(err)
	_, err = s.p4api.RunShelve("-c", 1.5)
	s.Require().Error(err)
	opened, err := s.p4api.Run("opened")
	s.Require().NoError(err)
	s.Len(opened, 1)

	change, err := s.p4api.RunFetch("change")
	s.Require().NoError(err)
	spec := map[string]interface{}{}
	for k, v := range change {
		spec[k] = v
	}
	spec["Description"] = "plain map\n"
	res, err := s.p4api.RunSubmit(spec)
	s.Require().NoError(err)
	s.NotEmpty(res)
	opened, err = s.p4api.Run("opened")
	s.Require().NoError(err)
	s.Empty(opened)

	_, err = s.p4api.Run("edit", "sub/f000.txt")
	s.Require().NoError(err)
	change, err = s.p4api.RunFetch("change")
	s.Require().NoError(err)
	change["Description"] = "numbered\n"
	msg, err := s.p4api.RunSave("change", change)
	s.Require().NoError(err)
	var n int64
	_, err = fmt.Sscanf(msg.String(), "Change %d created", &n)
	s.Require().NoError(err, msg.String())
	res, err = s.p4api.RunSubmit("-c", n)
	s.Require().NoError(err)
	s.NotEmpty(res)
	opened, err = s.p4api.Run("opened")
	s.Require().NoError(err)
	s.Empty(opened)
	desc, err := s.p4api.Run("describe", "-s", strconv.FormatInt(n, 10))
	s.Require().NoError(err)
	s.Require().NotEmpty(desc)
	s.Equal("submitted", desc[0].(Dictionary)["status"])
}

type panicOnStatHandler struct{ NewOutputHandler }

func (h *panicOnStatHandler) HandleStat(d Dictionary) P4OutputHandlerResult {
	panic("info failure")
}

func (s *PerforceTestSuite) TestServerLevelRaisesACallbackPanic() {
	_, err := s.p4api.Connect()
	s.Require().NoError(err)
	s.p4api.SetHandler(&panicOnStatHandler{})
	rec := s.runRecovered(func() { _, _ = s.p4api.ServerLevel() })
	s.p4api.SetHandler(nil)
	s.Equal("info failure", rec)
	res, err := s.p4api.Run("depots")
	s.Require().NoError(err)
	s.NotEmpty(res)
}

type closingHandler struct {
	NewOutputHandler
	p     *P4
	calls int
}

func (h *closingHandler) HandleStat(d Dictionary) P4OutputHandlerResult {
	h.calls++
	if h.calls == 1 {
		h.p.Close()
	}
	return P4OUTPUTHANDLER_REPORT
}

func (s *PerforceTestSuite) TestCloseInACallbackClosesAfterTheCommand() {
	s.submitTextFiles("many", 10)
	p := New()
	_, _ = p.SetCharset("none")
	p.SetPort(s.p4Port)
	p.SetUser(s.p4api.User())
	p.SetPassword(sbdPass)
	_, err := p.Connect()
	s.Require().NoError(err)
	h := &closingHandler{p: p}
	p.SetHandler(h)
	res, err := p.Run("files", "//...")
	s.Require().NoError(err)
	s.Len(res, 10)
	s.Equal(10, h.calls)
	s.False(p.Connected())
	p.Close()
}

type closingKeepAlive struct {
	p     *P4
	calls int
}

func (k *closingKeepAlive) IsAlive() bool {
	k.calls++
	if k.calls == 1 {
		k.p.Close()
	}
	return true
}

type closingWriter struct {
	p *P4
	bytes.Buffer
}

func (w *closingWriter) Write(b []byte) (int, error) {
	w.p.Close()
	return w.Buffer.Write(b)
}

func (s *PerforceTestSuite) connectSecondP4() *P4 {
	p := New()
	_, _ = p.SetCharset("none")
	p.SetPort(s.p4Port)
	p.SetUser(s.p4api.User())
	p.SetPassword(sbdPass)
	_, err := p.Connect()
	s.Require().NoError(err)
	return p
}

func (s *PerforceTestSuite) TestCloseInACallbackDuringRunContextWithABreak() {
	s.submitTextFiles("many", 10)
	p := s.connectSecondP4()
	defer p.Close()
	p.SetBreak(&deadlineKeepAlive{deadline: time.Now().Add(time.Hour)})
	h := &closingHandler{p: p}
	p.SetHandler(h)
	res, err := p.RunContext(context.Background(), "files", "//...")
	s.Require().NoError(err)
	s.Len(res, 10)
	s.False(p.Connected())
	p.Close()
}

func (s *PerforceTestSuite) TestCloseInAKeepAlive() {
	s.createClient()
	s.slowCommandTrigger("counters", 1)
	p, stop := s.connectOverTCP()
	defer stop()
	k := &closingKeepAlive{p: p}
	p.SetBreak(k)
	_, err := p.RunContext(context.Background(), "counters")
	s.Require().NoError(err)
	s.Require().Positive(k.calls, "The keepalive was never asked during the command")
	s.False(p.Connected())
	p.Close()
}

func (s *PerforceTestSuite) TestCloseInAPrintWriter() {
	s.createClient()
	s.submitBinaryFile("close_in_print.bin", 1<<16)
	p := s.connectSecondP4()
	defer p.Close()
	w := &closingWriter{p: p}
	n, err := p.Print("//depot/close_in_print.bin").WriteTo(w)
	s.Require().NoError(err)
	s.Equal(int64(1<<16), n)
	s.Equal(1<<16, w.Len())
	s.False(p.Connected())
	p.Close()
}

type closeAfterDropKeepAlive struct {
	p     *P4
	drop  func()
	once  sync.Once
	calls int
}

func (k *closeAfterDropKeepAlive) IsAlive() bool {
	k.calls++
	k.once.Do(k.drop)
	k.p.Close()
	return true
}

func (s *PerforceTestSuite) TestCloseInAKeepAliveAfterTheConnectionDrops() {
	p, stop := s.tcpServer()
	defer stop()
	s.slowTriggerOn(p, "counters", 5)
	proxy := s.startDropProxy(p.Port())
	defer proxy.drop()
	q := New()
	defer q.Close()
	_, _ = q.SetCharset("none")
	q.SetPort(proxy.ln.Addr().String())
	q.SetUser(p.User())
	q.SetPassword(sbdPass)
	_, err := q.Connect()
	s.Require().NoError(err)
	_, err = q.RunLogin()
	s.Require().NoError(err)
	k := &closeAfterDropKeepAlive{p: q, drop: proxy.drop}
	q.SetBreak(k)
	_, err = q.Run("counters")
	s.Error(err)
	s.Positive(k.calls)
	s.Nil(q.handle)
}

func (s *PerforceTestSuite) TestSpecIteratorStopsWhenAHandlerCloses() {
	_, err := s.p4api.Connect()
	s.Require().NoError(err)
	for _, l := range []string{"closela", "closelb"} {
		_, err = s.p4api.RunSave("label", Dictionary{"Label": l, "Owner": s.p4api.User(), "View": []string{"//depot/..."}})
		s.Require().NoError(err)
	}
	p := s.connectSecondP4()
	defer p.Close()
	p.SetHandler(&closingHandler{p: p})
	_, err = p.SpecIterator("labels")
	s.ErrorContains(err, "closed")
	s.Nil(p.handle)
}

type closeCountingKeepAlive struct {
	p             *P4
	active        bool
	calls         int
	freedInCallee int
}

func (k *closeCountingKeepAlive) IsAlive() bool {
	if !k.active {
		return true
	}
	k.calls++
	k.p.Close()
	if k.p.handle == nil {
		k.freedInCallee++
	}
	return true
}

func (s *PerforceTestSuite) TestCloseInAKeepAliveDuringDisconnect() {
	p, stop := s.tcpServer()
	defer stop()
	k := &closeCountingKeepAlive{p: p}
	p.SetBreak(k)
	_, err := p.Run("info")
	s.Require().NoError(err)
	k.active = true
	_, _ = p.Disconnect()
	s.Positive(k.calls, "Disconnect never asked the keepalive")
	s.Zero(k.freedInCallee)
	s.Nil(p.handle)
}

func (s *PerforceTestSuite) TestCloseInAKeepAliveDuringConnectedAfterADrop() {
	p, stop := s.tcpServer()
	defer stop()
	for attempt := 0; attempt < 5; attempt++ {
		proxy := s.startDropProxy(p.Port())
		q := New()
		_, _ = q.SetCharset("none")
		q.SetPort(proxy.ln.Addr().String())
		q.SetUser(p.User())
		_, err := q.Connect()
		s.Require().NoError(err)
		k := &closeCountingKeepAlive{p: q}
		q.SetBreak(k)
		_, err = q.Run("info")
		s.Require().NoError(err)
		proxy.drop()
		_, _ = q.Run("info")
		k.active = true
		s.False(q.Connected())
		s.Zero(k.freedInCallee)
		asked := k.calls > 0
		if asked {
			s.Nil(q.handle)
		}
		q.Close()
		if asked {
			return
		}
	}
	s.Fail("Connected never asked the keepalive")
}

func (s *PerforceTestSuite) TestRunAfterCloseReturnsAnError() {
	p := New()
	p.Close()
	res, err := p.Run("info")
	s.Nil(res)
	s.ErrorContains(err, "closed")
}

func (s *PerforceTestSuite) TestRetryAndTokenSettingsAfterClose() {
	p := New()
	p.Close()
	s.Error(p.SetRPCRetries(1))
	s.Equal(0, p.RPCRetries())
	s.Error(p.SetAccessToken("token"))
	s.Equal("", p.password2())
}

func (s *PerforceTestSuite) TestSaveGroupWithStringsForListFields() {
	if !s.p4api.Connected() {
		_, err := s.p4api.Connect()
		s.Require().NoError(err)
	}
	user := s.p4api.User()
	group, err := s.p4api.RunFetch("group", "stringlists")
	s.Require().NoError(err)
	group["Users"] = user
	group["Owners"] = user
	_, err = s.p4api.RunSave("group", group)
	s.Require().NoError(err)
	saved, err := s.p4api.RunFetch("group", "stringlists")
	s.Require().NoError(err)
	s.Equal([]string{user}, saved["Users"])
	s.Equal([]string{user}, saved["Owners"])
}

func (s *PerforceTestSuite) TestFormatSpecRejectsAListForATextField() {
	if !s.p4api.Connected() {
		_, err := s.p4api.Connect()
		s.Require().NoError(err)
	}
	label, err := s.p4api.RunFetch("label", "listdescription")
	s.Require().NoError(err)
	label["Description"] = []string{"first", "second"}
	_, err = s.p4api.FormatSpec("label", label)
	s.Require().Error(err)
	s.Contains(err.Error(), `"Description"`)
	_, err = s.p4api.RunSave("label", label)
	s.Require().Error(err)
	labels, err := s.p4api.Run("labels", "-e", "listdescription")
	s.Require().NoError(err)
	s.Empty(labels)
}

type panickingKeepAlive struct{ calls int }

func (k *panickingKeepAlive) IsAlive() bool {
	k.calls++
	panic("keepalive panic")
}

type panickingWriter struct{}

func (w *panickingWriter) Write(b []byte) (int, error) { panic("writer panic") }

func (s *PerforceTestSuite) TestSetInputKeepsNULBytes() {
	s.submitTextFiles("nulinput", 1)
	rev := "//depot/nulinput/f000.txt#1"
	value := "ab\x00cd"
	s.p4api.SetInput(value)
	_, err := s.p4api.Run("attribute", "-f", "-i", "-n", "nulattr", rev)
	s.Require().NoError(err)
	res, err := s.p4api.Run("print", "-q", "-T", "nulattr", rev)
	s.Require().NoError(err)
	got := ""
	for _, r := range res {
		if d, ok := r.(P4Data); ok {
			got += string(d)
		}
	}
	s.Equal(value, got)
}

func (s *PerforceTestSuite) TestKeepAlivePanicLeavesP4Usable() {
	s.submitTextFiles("kapanic", 2)
	p := s.connectSecondP4()
	defer p.Close()
	k := &panickingKeepAlive{}
	p.SetBreak(k)
	recovered := s.runRecovered(func() { _, _ = p.Run("files", "//...") })
	p.SetBreak(nil)
	s.Require().Positive(k.calls, "The keepalive was never asked during the command")
	s.Equal("keepalive panic", recovered)
	_, err := p.Run("depots")
	s.NoError(err)
}

func (s *PerforceTestSuite) TestFileBufferPanicLeavesP4Usable() {
	s.submitTextFiles("fbpanic", 1)
	p := s.connectSecondP4()
	defer p.Close()
	recovered := s.runRecovered(func() { _, _ = p.Print("//depot/fbpanic/f000.txt").WriteTo(&panickingWriter{}) })
	s.Equal("writer panic", recovered)
	_, err := p.Run("depots")
	s.NoError(err)
}

func (s *PerforceTestSuite) TestActionResolveIllegalReplyIsSkippedWithAWarning() {
	s.submitTextFiles("actionresolve", 1)
	_, err := s.p4api.Run("integ", "-Rb", "//depot/actionresolve/f000.txt", "//depot/actionresolve/g000.txt")
	s.Require().NoError(err)
	scheduled, err := s.p4api.Run("resolve", "-n")
	s.Require().NoError(err)
	s.Require().NotEmpty(scheduled)
	s.p4api.SetResolveHandler(&replyResolver{reply: P4MergeStatus(77)})
	res, _ := s.p4api.Run("resolve")
	s.p4api.SetResolveHandler(nil)
	warned := false
	for _, r := range res {
		if m, ok := r.(P4Message); ok && strings.Contains(m.String(), "Illegal response : '77'") {
			warned = true
		}
	}
	s.True(warned, "No warning for an illegal resolve reply: %v", res)
	after, err := s.p4api.Run("resolve", "-n")
	s.Require().NoError(err)
	s.Len(after, len(scheduled))
}

func (s *PerforceTestSuite) TestFormatSpecKeepsFieldsEndingInDigits() {
	_, err := s.p4api.Connect()
	s.Require().NoError(err)
	jobspec, err := s.p4api.RunFetch("jobspec")
	s.Require().NoError(err)
	fields := jobspec["Fields"].([]string)
	jobspec["Fields"] = append(fields, "110 Phase0 word 32 optional", "111 Phase2 word 32 optional")
	_, err = s.p4api.RunSave("jobspec", jobspec)
	s.Require().NoError(err)

	job, err := s.p4api.RunFetch("job")
	s.Require().NoError(err)
	job["Description"] = "digits\n"
	job["Phase0"] = "zero"
	job["Phase2"] = "two"
	_, err = s.p4api.RunSave("job", job)
	s.Require().NoError(err)
	saved, err := s.p4api.RunFetch("job", "job000001")
	s.Require().NoError(err)
	s.Equal("zero", saved["Phase0"])
	s.Equal("two", saved["Phase2"])

	saved["Description"] = "digits again\n"
	_, err = s.p4api.RunSave("job", saved)
	s.Require().NoError(err)
	again, err := s.p4api.RunFetch("job", "job000001")
	s.Require().NoError(err)
	s.Equal("zero", again["Phase0"])
	s.Equal("two", again["Phase2"])
}

func (s *PerforceTestSuite) TestRunRejectsNULInArguments() {
	s.submitTextFiles("nulbytes", 3)
	_, err := s.p4api.Run("edit", "//depot/nulbytes/...")
	s.Require().NoError(err)
	_, err = s.p4api.Run("revert", "//depot/nulbytes/...\x00/f001.txt")
	s.Require().Error(err)
	s.Contains(err.Error(), "argument 1 contains a NUL byte")
	_, err = s.p4api.Run("rev\x00ert", "//depot/nulbytes/f001.txt")
	s.Require().Error(err)
	opened, err := s.p4api.Run("opened")
	s.Require().NoError(err)
	s.Len(opened, 3)
}

const rateLimitServerLevel = 63

func (s *PerforceTestSuite) tcpServer() (*P4, func()) {
	if !s.p4api.Connected() {
		_, err := s.p4api.Connect()
		s.Require().NoError(err)
	}
	return s.connectOverTCP()
}

func (s *PerforceTestSuite) TestRetryAndTokenSettingsMatchTheP4APILevel() {
	p := New()
	defer p.Close()
	level := p.ApiLevel()
	want := level >= 101
	s.Equal(want, p.SetRPCRetries(0) == nil, "SetRPCRetries support does not match P4API client level %d", level)
	s.Equal(want, p.SetAccessToken("") == nil, "SetAccessToken support does not match P4API client level %d", level)
}

func rpcRetriesSupported() bool {
	p := New()
	defer p.Close()
	return p.SetRPCRetries(0) == nil
}

func (s *PerforceTestSuite) countLogCommand(cmd string) int {
	data, err := os.ReadFile(filepath.Join(s.serverRoot, "tcp.log"))
	s.Require().NoError(err)
	n := 0
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasSuffix(strings.TrimRight(line, "\r "), "'user-"+cmd+"'") {
			n++
		}
	}
	return n
}

func (s *PerforceTestSuite) slowTriggerOn(p *P4, cmd string, seconds int) {
	sleep := fmt.Sprintf("sleep %d", seconds)
	if runtime.GOOS == "windows" {
		sleep = fmt.Sprintf("powershell -NoProfile -Command Start-Sleep %d", seconds)
	}
	triggers, err := p.RunFetch("triggers")
	s.Require().NoError(err)
	triggers["Triggers"] = []string{fmt.Sprintf(`slow command pre-user-%s "%s"`, cmd, sleep)}
	_, err = p.RunSave("triggers", triggers)
	s.Require().NoError(err)
	_, err = p.Disconnect()
	s.Require().NoError(err)
	_, err = p.Connect()
	s.Require().NoError(err)
	_, err = p.Run("info")
	s.Require().NoError(err)
}

func (s *PerforceTestSuite) rateLimitServer(p *P4) bool {
	level, err := p.ServerLevel()
	s.Require().NoError(err)
	if level < rateLimitServerLevel {
		s.T().Skip("rate limits need a 2026.2 server")
		return false
	}
	return true
}

func (s *PerforceTestSuite) holdRateLimitSlot(p *P4, seconds int) chan error {
	group, err := p.RunFetch("group", "ratelimited")
	s.Require().NoError(err)
	group["MaxCommands"] = "1"
	group["Users"] = []string{p.User()}
	_, err = p.RunSave("group", group)
	s.Require().NoError(err)
	s.slowTriggerOn(p, "counters", seconds)

	done := make(chan error, 1)
	holder := New()
	_, _ = holder.SetCharset("none")
	holder.SetPort(p.Port())
	holder.SetUser(p.User())
	holder.SetPassword(sbdPass)
	_, err = holder.Connect()
	s.Require().NoError(err)
	go func() {
		defer holder.Close()
		_, err := holder.Run("counters")
		_, _ = holder.Disconnect()
		done <- err
	}()

	deadline := time.Now().Add(10 * time.Second)
	for {
		_, err := p.Run("changes", "-m1")
		if err != nil && strings.Contains(err.Error(), "rate limit") {
			return done
		}
		s.Require().True(time.Now().Before(deadline), "the rate limit never refused a command: %v", err)
		time.Sleep(100 * time.Millisecond)
	}
}

func (s *PerforceTestSuite) TestRateLimitedCommandFailsByDefault() {
	p, stop := s.tcpServer()
	defer stop()
	if !s.rateLimitServer(p) {
		return
	}
	done := s.holdRateLimitSlot(p, 4)
	defer func() { <-done }()
	before := s.countLogCommand("changes")
	_, err := p.Run("changes")
	s.Require().Error(err)
	s.Contains(err.Error(), "rate limit")
	s.Equal(1, s.countLogCommand("changes")-before)
}

func (s *PerforceTestSuite) requireRPCRetries() bool {
	if !rpcRetriesSupported() {
		s.T().Skip("SetRPCRetries needs P4API 2026.2")
		return false
	}
	return true
}

func (s *PerforceTestSuite) TestRPCRetriesRecoverFromRateLimit() {
	if !s.requireRPCRetries() {
		return
	}
	p, stop := s.tcpServer()
	defer stop()
	if !s.rateLimitServer(p) {
		return
	}
	done := s.holdRateLimitSlot(p, 3)
	defer func() { <-done }()
	s.Require().NoError(p.SetRPCRetries(10))
	before := s.countLogCommand("changes")
	res, err := p.Run("changes")
	s.Require().NoError(err)
	for _, r := range res {
		_, isMsg := r.(P4Message)
		s.False(isMsg, "unexpected message %v", r)
	}
	s.Greater(s.countLogCommand("changes")-before, 1, "the command was never refused")
}

type messageRecorder struct {
	NewOutputHandler
	messages []string
}

func (m *messageRecorder) HandleStat(d Dictionary) P4OutputHandlerResult {
	return P4OUTPUTHANDLER_REPORT
}

func (m *messageRecorder) HandleMessage(msg P4Message) P4OutputHandlerResult {
	m.messages = append(m.messages, msg.String())
	return P4OUTPUTHANDLER_REPORT
}

func (s *PerforceTestSuite) TestRPCRetriesReportOnlyTheLastRateLimitError() {
	if !s.requireRPCRetries() {
		return
	}
	p, stop := s.tcpServer()
	defer stop()
	if !s.rateLimitServer(p) {
		return
	}
	done := s.holdRateLimitSlot(p, 8)
	defer func() { <-done }()
	s.Require().NoError(p.SetRPCRetries(2))
	rec := &messageRecorder{}
	p.SetHandler(rec)
	before := s.countLogCommand("changes")
	res, err := p.Run("changes")
	p.SetHandler(nil)
	s.Require().Error(err)
	s.Contains(err.Error(), "rate limit")
	msgs := 0
	for _, r := range res {
		if m, ok := r.(P4Message); ok {
			msgs++
			s.Contains(m.String(), "rate limit")
		}
	}
	s.Equal(1, msgs)
	s.Require().Len(rec.messages, 1)
	s.Contains(rec.messages[0], "rate limit")
	s.Equal(3, s.countLogCommand("changes")-before)
}

func (s *PerforceTestSuite) TestRPCRetriesResendInput() {
	if !s.requireRPCRetries() {
		return
	}
	p, stop := s.tcpServer()
	defer stop()
	if !s.rateLimitServer(p) {
		return
	}
	done := s.holdRateLimitSlot(p, 3)
	defer func() { <-done }()
	s.Require().NoError(p.SetRPCRetries(10))
	before := s.countLogCommand("label -i")
	_, err := p.RunSave("label", Dictionary{"Label": "retried", "Owner": p.User(), "View": []string{"//depot/..."}})
	s.Require().NoError(err)
	s.Greater(s.countLogCommand("label -i")-before, 1, "the save was never refused")
	labels, err := p.Run("labels")
	s.Require().NoError(err)
	s.Require().Len(labels, 1)
	s.Equal("retried", labels[0].(Dictionary)["label"])
}

func (s *PerforceTestSuite) TestRPCRetriesHideRetriedErrorsFromHandler() {
	if !s.requireRPCRetries() {
		return
	}
	p, stop := s.tcpServer()
	defer stop()
	if !s.rateLimitServer(p) {
		return
	}
	_, err := p.RunSave("label", Dictionary{"Label": "listed", "Owner": p.User(), "View": []string{"//depot/..."}})
	s.Require().NoError(err)
	done := s.holdRateLimitSlot(p, 3)
	defer func() { <-done }()
	s.Require().NoError(p.SetRPCRetries(10))
	rec := &messageRecorder{}
	p.SetHandler(rec)
	before := s.countLogCommand("labels")
	labels, err := p.Run("labels")
	p.SetHandler(nil)
	s.Require().NoError(err)
	s.Greater(s.countLogCommand("labels")-before, 1, "the command was never refused")
	s.Empty(rec.messages)
	s.Require().Len(labels, 1)
	s.Equal("listed", labels[0].(Dictionary)["label"])
	s.True(p.Connected())
	labels, err = p.Run("labels")
	s.Require().NoError(err)
	s.Len(labels, 1)
}

func (s *PerforceTestSuite) TestSetBreakCancelIsNotRetried() {
	if !s.requireRPCRetries() {
		return
	}
	p, stop := s.tcpServer()
	defer stop()
	s.Require().NoError(p.SetRPCRetries(2))
	s.slowTriggerOn(p, "counters", 5)
	before := s.countLogCommand("counters")
	brokenBefore := s.countLogText("broken")
	p.SetBreak(&deadlineKeepAlive{deadline: time.Now().Add(300 * time.Millisecond)})
	start := time.Now()
	_, err := p.Run("counters")
	p.SetBreak(nil)
	s.Require().Error(err)
	s.Contains(err.Error(), "Command cancelled")
	s.Less(time.Since(start), 4*time.Second)
	s.Equal(1, s.countLogCommand("counters")-before)
	s.requireReconnectedAfterCancel(p, "a cancel with rpc retries")
	s.Equal(2, p.RPCRetries())
	s.Eventually(func() bool { return s.countLogText("broken") > brokenBefore }, 30*time.Second, 100*time.Millisecond)
	time.Sleep(2 * time.Second)
	s.Equal(1, s.countLogText("broken")-brokenBefore, "The cancelled command was retried on new connections")
}

func (s *PerforceTestSuite) countLogText(text string) int {
	data, err := os.ReadFile(filepath.Join(s.serverRoot, "tcp.log"))
	s.Require().NoError(err)
	return strings.Count(string(data), text)
}

type dropProxy struct {
	ln    net.Listener
	mu    sync.Mutex
	conns []net.Conn
}

func (s *PerforceTestSuite) startDropProxy(target string) *dropProxy {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	s.Require().NoError(err)
	d := &dropProxy{ln: ln}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			up, err := net.Dial("tcp", target)
			if err != nil {
				c.Close()
				continue
			}
			d.mu.Lock()
			d.conns = append(d.conns, c, up)
			d.mu.Unlock()
			go func() { _, _ = io.Copy(up, c); up.Close() }()
			go func() { _, _ = io.Copy(c, up); c.Close() }()
		}
	}()
	return d
}

func (d *dropProxy) drop() {
	d.ln.Close()
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, c := range d.conns {
		c.Close()
	}
}

type dropOnceKeepAlive struct {
	drop func()
	once sync.Once
}

func (k *dropOnceKeepAlive) IsAlive() bool {
	k.once.Do(k.drop)
	return true
}

func (s *PerforceTestSuite) TestRPCRetriesDoNotRetryADroppedConnection() {
	if !s.requireRPCRetries() {
		return
	}
	p, stop := s.tcpServer()
	defer stop()
	s.slowTriggerOn(p, "counters", 5)
	proxy := s.startDropProxy(p.Port())
	defer proxy.drop()
	q := New()
	defer q.Close()
	_, _ = q.SetCharset("none")
	q.SetPort(proxy.ln.Addr().String())
	q.SetUser(p.User())
	q.SetPassword(sbdPass)
	_, err := q.Connect()
	s.Require().NoError(err)
	_, err = q.RunLogin()
	s.Require().NoError(err)
	s.Require().NoError(q.SetRPCRetries(2))
	q.SetBreak(&dropOnceKeepAlive{drop: proxy.drop})
	_, err = q.Run("counters")
	q.SetBreak(nil)
	s.Require().Error(err)
	s.NotContains(err.Error(), "Connect to server failed")
}

func (s *PerforceTestSuite) TestRPCRetriesStillApplyAfterCancel() {
	if !s.requireRPCRetries() {
		return
	}
	p, stop := s.tcpServer()
	defer stop()
	if !s.rateLimitServer(p) {
		return
	}
	done := s.holdRateLimitSlot(p, 4)
	defer func() { <-done }()
	s.Require().NoError(p.SetRPCRetries(10))
	p.SetBreak(&deadlineKeepAlive{deadline: time.Now().Add(300 * time.Millisecond)})
	_, err := p.Run("counters")
	p.SetBreak(nil)
	s.Require().Error(err)
	s.Contains(err.Error(), "Command cancelled")
	before := s.countLogCommand("changes")
	_, err = p.Run("changes")
	s.Require().NoError(err)
	s.Greater(s.countLogCommand("changes")-before, 1, "the command after the cancel was not retried")
}

func (s *PerforceTestSuite) TestRPCRetriesSetting() {
	p := New()
	defer p.Close()
	if !rpcRetriesSupported() {
		err := p.SetRPCRetries(1)
		s.Require().Error(err)
		s.Contains(err.Error(), "needs P4API 2026.2")
		s.Equal(0, p.RPCRetries())
		err = p.SetAccessToken("x")
		s.Require().Error(err)
		s.Contains(err.Error(), "needs P4API 2026.2")
		return
	}
	s.Equal(0, p.RPCRetries())
	s.Require().NoError(p.SetRPCRetries(3))
	p.SetPort(s.p4Port)
	p.SetUser(s.p4api.User())
	_, _ = p.SetCharset("none")
	_, err := p.Connect()
	s.Require().NoError(err)
	s.Equal(3, p.RPCRetries())
	s.Error(p.SetRPCRetries(-1))
	s.Equal(3, p.RPCRetries())
	tooMany := int64(math.MaxInt32)
	tooMany++
	if int64(int(tooMany)) == tooMany {
		s.Error(p.SetRPCRetries(int(tooMany)))
		s.Equal(3, p.RPCRetries())
	}
	s.Require().NoError(p.SetRPCRetries(math.MaxInt32))
	s.Equal(math.MaxInt32, p.RPCRetries())
	s.Require().NoError(p.SetRPCRetries(3))
	_, err = p.Disconnect()
	s.Require().NoError(err)
	_, err = p.Connect()
	s.Require().NoError(err)
	s.Equal(3, p.RPCRetries())
	s.Require().NoError(p.SetRPCRetries(0))
	s.Equal(0, p.RPCRetries())
	s.Error(p.SetAccessToken("a\x00b"))
	_, _ = p.Disconnect()
}

func (s *PerforceTestSuite) TestAccessTokenIsSentToTheServer() {
	if !s.requireRPCRetries() {
		return
	}
	if os.Getenv("P4ACCESSTOKEN") != "" {
		s.T().Skip("P4ACCESSTOKEN is set in this environment")
	}
	_, err := s.p4api.Connect()
	s.Require().NoError(err)
	if !s.rateLimitServer(s.p4api) {
		return
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	s.Require().NoError(err)
	unused := listener.Addr().String()
	listener.Close()
	_, err = s.p4api.Run("configure", "set", "any#auth.idp.issuer_url=http://"+unused)
	s.Require().NoError(err)
	_, err = s.p4api.Run("configure", "set", "any#auth.idp.audience=p4go-test")
	s.Require().NoError(err)

	p, stop := s.tcpServer()
	defer stop()
	secret := "p4go-test-access-token"
	rejected := "IdP token validation failed"
	logged := func() int {
		data, err := os.ReadFile(filepath.Join(s.serverRoot, "tcp.log"))
		s.Require().NoError(err)
		return strings.Count(string(data), rejected)
	}
	connect := func() *P4 {
		t := New()
		_, _ = t.SetCharset("none")
		t.SetPort(p.Port())
		t.SetUser(p.User())
		t.SetTicketFile(filepath.Join(s.serverRoot, "no-tickets"))
		_, err := t.Connect()
		s.Require().NoError(err)
		return t
	}

	tp := connect()
	defer tp.Close()
	_, err = tp.Run("depots")
	s.Require().Error(err)
	s.Equal(0, logged())

	s.Require().NoError(tp.SetAccessToken(secret))
	_, err = tp.Run("depots")
	s.Require().Error(err)
	s.NotContains(err.Error(), secret)
	s.Equal(1, logged())

	s.Require().NoError(tp.SetAccessToken(""))
	_, err = tp.Run("depots")
	s.Require().Error(err)
	s.Equal(1, logged())

	s.T().Setenv("P4ACCESSTOKEN", secret)
	ep := connect()
	defer ep.Close()
	_, err = ep.Run("depots")
	s.Require().Error(err)
	s.Equal(2, logged())
}

type runMergeResolver struct {
	merged *bool
}

func (r *runMergeResolver) Resolve(md P4MergeData) P4MergeStatus {
	m := md.RunMerge()
	r.merged = &m
	return P4MD_THEIRS
}

func (s *PerforceTestSuite) TestRunMergeReturnsFalseWhenTheMergeToolFails() {
	if s.windowsTest() && !rpcRetriesSupported() {
		s.T().Skip("merge tool exit codes need P4API 2026.2 on Windows")
	}
	s.scheduleContentResolve()
	tool := filepath.Join(s.testRoot, "failing_merge.sh")
	script := "#!/bin/sh\nexit 1\n"
	if s.windowsTest() {
		tool = filepath.Join(s.testRoot, "failing_merge.bat")
		script = "@exit /b 1\r\n"
	}
	s.Require().NoError(os.WriteFile(tool, []byte(script), 0755))
	s.T().Setenv("P4MERGE", tool)
	r := &runMergeResolver{}
	s.p4api.SetResolveHandler(r)
	_, err := s.p4api.Run("resolve")
	s.p4api.SetResolveHandler(nil)
	s.Require().NoError(err)
	s.Require().NotNil(r.merged)
	s.False(*r.merged)
}

func (s *PerforceTestSuite) TestMap() {
	clientMap := NewMap()
	defer clientMap.Close()

	assert.Empty(s.T(), clientMap.Array())

	clientMap.Insert("//depot/main/...", "//ws/main/...", P4MAP_INCLUDE)
	assert.NotEmpty(s.T(), clientMap)
	require.Len(s.T(), clientMap.Array(), 1)

	clientMap.Insert("//depot/live/...", "//ws/live/...", P4MAP_INCLUDE)
	require.Len(s.T(), clientMap.Array(), 2)

	clientMap.Insert("//depot/bad/...", "//ws/live/bad/...", P4MAP_INCLUDE)
	require.Len(s.T(), clientMap.Array(), 4)

	// Basic translation
	assert.Equal(s.T(), "//depot/main/foo/bar", clientMap.Translate("//ws/main/foo/bar", 1), "Translate (success)")
	assert.Equal(s.T(), "//ws/main/foo/bar", clientMap.Translate("//depot/main/foo/bar", 0), "Translate (success)")

	// Map joining. Create another map, and join it to the first
	wsMap := NewMap()
	defer wsMap.Close()
	assert.Empty(s.T(), wsMap.Array())
	wsMap.Insert("//ws/...", "/home/user/ws/...", P4MAP_INCLUDE)
	assert.NotEmpty(s.T(), wsMap.Array())
	require.Len(s.T(), wsMap.Array(), 1)

	rootMap := JoinMap(clientMap, wsMap)
	assert.NotEmpty(s.T(), rootMap.Array())

	// Now translate a depot path to a local path
	p := rootMap.Translate("//depot/main/foo/bar", 0)
	assert.Equal(s.T(), "/home/user/ws/main/foo/bar", p)

	// Now reverse the mappings and try again
	rootMap.Reverse()
	p = rootMap.Translate("/home/user/ws/main/foo/bar", 0)
	assert.Equal(s.T(), "//depot/main/foo/bar", p)

	// Check space handling in mappings. Insert using both methods. With,
	// and without quotes.
	spaceMap := NewMap()
	defer spaceMap.Close()
	spaceMap.Insert("//depot/space dir1/...", "//ws/space 1/...", P4MAP_INCLUDE)
	spaceMap.Insert("//depot/space dir2/...", "//ws/space 2/...", P4MAP_INCLUDE)
	spaceMap.Insert("//depot/space dir3/...", "//ws/space 3/...", P4MAP_INCLUDE)

	// Test the results using translation.
	p = spaceMap.Translate("//depot/space dir1/foo", 0)
	assert.Equal(s.T(), "//ws/space 1/foo", p)

	p = spaceMap.Translate("//depot/space dir2/foo", 0)
	assert.Equal(s.T(), "//ws/space 2/foo", p)

	p = spaceMap.Translate("//depot/space dir3/foo", 0)
	assert.Equal(s.T(), "//ws/space 3/foo", p)
}

func (s *PerforceTestSuite) TestSpecs() {

	JOBSPEC :=
		`Job:	new
Status:	open
User:	super-user
Description:
	<enter description here>
`

	BRANCHSPEC :=
		`Branch:	test_branch
Update:	2011/01/01 00:00:00
Access:	2012/01/01 00:00:00
Owner:	test
Description: Created by test.
Options:	unlocked
View:     //depot/main/... //depot/rel/...
          //depot/main/... //depot/rel2/...  ## With Comments
		  ## New Comment line`

	CHANGESPEC :=
		`Change:	new
Client:	jmistry_mac_p4go
Date:	2012/01/01 00:00:00
User:	jmistry
Status:	new
Type:	restricted
JobStatus:	open
Jobs:	job000001
		job000002
Description:
	  <enter description here>
Files: //depot/filea
	  //depot/fileb
	  ## New Comment line
`

	CLIENTSPEC :=
		`Client:	test_client
Update:	2011/01/01 00:00:00
Access:	2012/01/01 00:00:00
Owner:	test
Host:	test_host
Description:
	  Created by test.
Root:	/test/path
AltRoots:
	  /alt/path
Options:	noallwrite noclobber nocompress unlocked nomodtime normdir
SubmitOptions:	submitunchanged
Stream:	//stream/main
StreamAtChange:	@200
LineEnd:	local
ServerID:	testid
View:
	  //depot/... //test_client/... ## Inline Comment
	  ## New Comment line`

	DEPOTSPEC :=
		`Depot:	spec
Owner:	test
Date:	2012/01/01 00:00:00
Description:
	  Created by test.
Type:	local
Address:	local
Suffix:	.p4s
Map:	spec/...
SpecMap:	//spec/... ## Inline Comment
	  ## New Comment line
	  -//spec/client/...`

	GROUPSPEC :=
		`Group:	test_group
MaxResults:	unset
MaxScanRows:	unset
MaxLockTime:	unset
Timeout:	43200
PasswordTimeout:	unset
Subgroups:	test_subgroup
Owners:	test_owner
Users:	test_user`

	LABELSPEC :=
		`Label:	label1
Update:	2005/03/07 09:51:29
Access:	2012/01/18 11:11:29
Owner:	jkao
Description:
	  Created by jkao.
Options:	unlocked noautoreload
Revision:	@1234
View:
	  //depot/... ## Inline Comment
	  ## New Comment line`

	PROTECTSPEC :=
		`Protections:
	  write user * * //...
	  super user test * //...`

	STREAMSPEC :=
		`Stream:	//stream/main
Update:	2011/01/01 00:00:00
Access:	2012/01/01 00:00:00
Owner:	test
Name:	main
Parent:	none
Type:	mainline
Description:
	  Created by test.
Options:	allsubmit unlocked toparent fromparent
Paths:
	  share ...
Remapped:
	  test/...	test_remap/...
Ignored:
	  excluded/...
View:
	  //stream/main/... ...
	  //stream/main/test/... test_remap/... ## Inline Comment
	  -//stream/...excluded/... ...excluded/...
	  ## New Comment line`

	TRIGGERSPEC :=
		`Triggers:
        name form-out change "/some/script"`

	TYPEMAPSPEC :=
		`TypeMap:
	  +l //....docx`

	USERSPEC :=
		`User:	test
Type:	standard
Email:	test@test
Update:	2011/01/01 00:00:00
Access:	2012/01/01 00:00:00
FullName:	test
JobView:	status=open
Password:	testpass
Reviews:	//depot/path/...
`
	SERVERSPEC :=
		`ServerID:	418777F0-F7A5-439B-BAFC-E790E7286188
Type:	server
Name:	Maser
Address:	1666
Services:	standard
Description:
	  Created by test.`

	LDAPSPEC :=
		`Name:     myLDAPconfig
Host:     openldap.example.com
Port:     389
Encryption:    tls
BindMethod:    search
Options: nodowncase nogetattrs norealminusername
SimplePattern: someuserid
SearchBaseDN:  ou=employees,dc=example,dc=com
SearchFilter:  (cn=%user%)
SearchScope:    subtree
GroupSearchScope:  subtree`

	REMOTESPEC :=
		`RemoteID:	 test_remote
Address:	 localhost:1666
Description:	 Test remote created.
DepotMap:	 //... //remote/test_depot/...`

	REPOSPEC :=
		`Repo:	//GD1/pizza
Owner:	test
Created:	2024/12/18 14:57:16
Description: Created by test.
Options:	lfs
GconnMirrorStatus:	disabled
GconnMirrorHideFetchUrl:	false`

	HOTFILESSPEC :=
		`HotFiles:
  //depot/project1/...
  //depot/project2/... text`

	assert.NotNil(s.T(), s.p4api, "Failed to create Perforce client")

	_, err := s.p4api.Connect()
	assert.Nil(s.T(), err, "Failed to connect to Perforce server")
	assert.True(s.T(), s.p4api.Connected(), "Failed to connect to Perforce server")

	// Job
	job, err := s.p4api.ParseSpec("job", JOBSPEC)
	if err != nil {
		s.T().Fatalf("Failed to parse job spec: %v", err)
	}

	assert.Equal(s.T(), job["Job"], "new", "Key 'Job' has unexpected value in job P4::Spec")
	assert.Equal(s.T(), job["Status"], "open", "Key 'Status' has unexpected value in job P4::Spec")
	assert.Equal(s.T(), job["User"], "super-user", "Key 'User' has unexpected value in job P4::Spec")
	assert.NotEmpty(s.T(), job["Description"], "Key 'Description' has unexpected value in job P4::Spec")

	// Branch
	branch, err := s.p4api.ParseSpec("branch", BRANCHSPEC)
	if err != nil {
		s.T().Fatalf("Failed to parse branch spec: %v", err)
	}
	fbranch, err := s.p4api.FormatSpec("branch", branch)
	if err != nil {
		s.T().Fatalf("Failed to format branch spec: %v", err)
	}
	branch, err = s.p4api.ParseSpec("branch", fbranch)
	if err != nil {
		s.T().Fatalf("Failed to parse branch spec: %v", err)
	}
	assert.Equal(s.T(), branch["Branch"], "test_branch", "Key 'Branch' has unexpected value in branch P4::Spec")
	assert.Equal(s.T(), branch["Update"], "2011/01/01 00:00:00", "Key 'Update' has unexpected value in branch P4::Spec")
	assert.Equal(s.T(), branch["Access"], "2012/01/01 00:00:00", "Key 'Access' has unexpected value in branch P4::Spec")
	assert.Equal(s.T(), branch["Owner"], "test", "Key 'Owner' has unexpected value in branch P4::Spec")
	assert.NotEmpty(s.T(), branch["Description"], "Created by test.", "Key 'Description' has unexpected value in branch P4::Spec")
	assert.Equal(s.T(), branch["Options"], "unlocked", "Key 'Options' has unexpected value in branch P4::Spec")
	assert.Equal(s.T(), branch["View"], []string{"//depot/main/... //depot/rel/...", "//depot/main/... //depot/rel2/... ## With Comments", "## New Comment line"}, "Key 'View' has unexpected value in branch P4::Spec")

	// Change
	change, err := s.p4api.ParseSpec("change", CHANGESPEC)
	if err != nil {
		s.T().Fatalf("Failed to parse change spec: %v", err)
	}

	assert.Equal(s.T(), change["Change"], "new", "Key 'Change' has unexpected value in change P4::Spec")
	assert.Equal(s.T(), change["Date"], "2012/01/01 00:00:00", "Key 'Date' has unexpected value in change P4::Spec")
	assert.Equal(s.T(), change["Client"], "jmistry_mac_p4go", "Key 'Client' has unexpected value in change P4::Spec")
	assert.Equal(s.T(), change["User"], "jmistry", "Key 'User' has unexpected value in change P4::Spec")
	assert.Equal(s.T(), change["Status"], "new", "Key 'Status' has unexpected value in change P4::Spec")
	assert.Equal(s.T(), change["Type"], "restricted", "Key 'Type' has unexpected value in change P4::Spec")
	assert.Equal(s.T(), change["JobStatus"], "open", "Key 'JobStatus' has unexpected value in change P4::Spec")
	assert.NotEmpty(s.T(), change["Description"], "Key 'Description' has unexpected value in change P4::Spec")
	assert.Equal(s.T(), change["Jobs"], []string{"job000001", "job000002"}, "Key 'Jobs' has unexpected value in change P4::Spec")
	assert.Equal(s.T(), change["Files"], []string{"//depot/filea", "//depot/fileb", "## New Comment line"}, "Key 'Files' has unexpected value in change P4::Spec")

	// Client
	client, err := s.p4api.ParseSpec("client", CLIENTSPEC)
	if err != nil {
		s.T().Fatalf("Failed to parse client spec: %v", err)
	}

	assert.Equal(s.T(), client["Client"], "test_client", "Key 'Client' has unexpected value in client P4::Spec")
	assert.Equal(s.T(), client["Update"], "2011/01/01 00:00:00", "Key 'Update' has unexpected value in client P4::Spec")
	assert.Equal(s.T(), client["Access"], "2012/01/01 00:00:00", "Key 'Access' has unexpected value in client P4::Spec")
	assert.Equal(s.T(), client["Owner"], "test", "Key 'Owner' has unexpected value in client P4::Spec")
	assert.Equal(s.T(), client["Host"], "test_host", "Key 'Host' has unexpected value in client P4::Spec")
	assert.Equal(s.T(), client["Root"], "/test/path", "Key 'Root' has unexpected value in client P4::Spec")
	assert.NotEmpty(s.T(), client["Description"], "Key 'Description' missing from client P4::Spec")
	assert.Equal(s.T(), client["AltRoots"], []string{"/alt/path"}, "Key 'AltRoots' has unexpected value in client P4::Spec")
	assert.Equal(s.T(), client["Options"], "noallwrite noclobber nocompress unlocked nomodtime normdir", "Key 'Options' has unexpected value in client P4::Spec")
	assert.Equal(s.T(), client["SubmitOptions"], "submitunchanged", "Key 'SubmitOptions' has unexpected value in client P4::Spec")
	assert.Equal(s.T(), client["LineEnd"], "local", "Key 'LineEnd' has unexpected value in client P4::Spec")
	assert.Equal(s.T(), client["Stream"], "//stream/main", "Key 'Stream' has unexpected value in client P4::Spec")
	assert.Equal(s.T(), client["StreamAtChange"], "@200", "Key 'StreamAtChange' has unexpected value in client P4::Spec")
	assert.Equal(s.T(), client["ServerID"], "testid", "Key 'ServerID' has unexpected value in client P4::Spec")
	assert.Equal(s.T(), client["View"], []string{"//depot/... //test_client/... ## Inline Comment", "## New Comment line"}, "Key 'View' has unexpected value in client P4::Spec")

	// Depot
	depot, err := s.p4api.ParseSpec("depot", DEPOTSPEC)
	if err != nil {
		s.T().Fatalf("Failed to parse depot spec: %v", err)
	}

	assert.Equal(s.T(), depot["Depot"], "spec", "Key 'Depot' has unexpected value in depot P4::Spec")
	assert.Equal(s.T(), depot["Owner"], "test", "Key 'Owner' has unexpected value in depot P4::Spec")
	assert.Equal(s.T(), depot["Date"], "2012/01/01 00:00:00", "Key 'Date' has unexpected value in depot P4::Spec")
	assert.NotEmpty(s.T(), depot["Description"], "Key 'Description' missing from depot P4::Spec")
	assert.Equal(s.T(), depot["Type"], "local", "Key 'Type' has unexpected value in depot P4::Spec")
	assert.Equal(s.T(), depot["Address"], "local", "Key 'Address' has unexpected value in depot P4::Spec")
	assert.Equal(s.T(), depot["Suffix"], ".p4s", "Key 'Suffix' has unexpected value in depot P4::Spec")
	assert.Equal(s.T(), depot["Map"], "spec/...", "Key 'Map' has unexpected value in depot P4::Spec")
	assert.Equal(s.T(), depot["SpecMap"], []string{"//spec/... ## Inline Comment", "## New Comment line", "-//spec/client/..."}, "Key 'SpecMap' has unexpected value in depot P4::Spec")

	// Group
	group, err := s.p4api.ParseSpec("group", GROUPSPEC)
	if err != nil {
		s.T().Fatalf("Failed to parse group spec: %v", err)
	}

	assert.Equal(s.T(), group["Group"], "test_group", "Key 'Group' has unexpected value in group P4::Spec")
	assert.Equal(s.T(), group["MaxResults"], "unset", "Key 'MaxResults' has unexpected value in group P4::Spec")
	assert.Equal(s.T(), group["MaxScanRows"], "unset", "Key 'MaxScanRows' has unexpected value in group P4::Spec")
	assert.Equal(s.T(), group["MaxLockTime"], "unset", "Key 'MaxLockTime' has unexpected value in group P4::Spec")
	assert.Equal(s.T(), group["Timeout"], "43200", "Key 'Timeout' has unexpected value in group P4::Spec")
	assert.Equal(s.T(), group["PasswordTimeout"], "unset", "Key 'PasswordTimeout' has unexpected value in group P4::Spec")
	assert.Equal(s.T(), group["Subgroups"], []string{"test_subgroup"}, "Key 'Subgroups' has unexpected value in group P4::Spec")
	assert.Equal(s.T(), group["Owners"], []string{"test_owner"}, "Key 'Owners' has unexpected value in group P4::Spec")
	assert.Equal(s.T(), group["Users"], []string{"test_user"}, "Key 'Users' has unexpected value in group P4::Spec")

	// Label
	label, err := s.p4api.ParseSpec("label", LABELSPEC)
	if err != nil {
		s.T().Fatalf("Failed to parse label spec: %v", err)
	}

	assert.Equal(s.T(), label["Label"], "label1", "Key 'Label' has unexpected value in label P4::Spec")
	assert.Equal(s.T(), label["Update"], "2005/03/07 09:51:29", "Key 'Update' has unexpected value in label P4::Spec")
	assert.Equal(s.T(), label["Access"], "2012/01/18 11:11:29", "Key 'Access' has unexpected value in label P4::Spec")
	assert.Equal(s.T(), label["Owner"], "jkao", "Key 'Owner' has unexpected value in label P4::Spec")
	assert.NotEmpty(s.T(), label["Description"], "Key 'Description' missing from label P4::Spec")
	assert.Equal(s.T(), label["Options"], "unlocked noautoreload", "Key 'Options' has unexpected value in label P4::Spec")
	assert.Equal(s.T(), label["Revision"], "@1234", "Key 'Revision' has unexpected value in label P4::Spec")
	assert.Equal(s.T(), label["View"], []string{"//depot/... ## Inline Comment", "## New Comment line"}, "Key 'View' has unexpected value in label P4::Spec")

	// Protect
	protect, err := s.p4api.ParseSpec("protect", PROTECTSPEC)
	if err != nil {
		s.T().Fatalf("Failed to parse protect spec: %v", err)
	}
	assert.Equal(s.T(), protect["Protections"], []string{"write user * * //...", "super user test * //..."}, "Key 'Protections' has unexpected value in protect P4::Spec")

	// Stream
	stream, err := s.p4api.ParseSpec("stream", STREAMSPEC)
	if err != nil {
		s.T().Fatalf("Failed to parse stream spec: %v", err)
	}

	assert.Equal(s.T(), stream["Stream"], "//stream/main", "Key 'Stream' has unexpected value in stream P4::Spec")
	assert.Equal(s.T(), stream["Update"], "2011/01/01 00:00:00", "Key 'Update' has unexpected value in stream P4::Spec")
	assert.Equal(s.T(), stream["Access"], "2012/01/01 00:00:00", "Key 'Access' has unexpected value in stream P4::Spec")
	assert.Equal(s.T(), stream["Owner"], "test", "Key 'Owner' has unexpected value in stream P4::Spec")
	assert.Equal(s.T(), stream["Name"], "main", "Key 'Name' has unexpected value in stream P4::Spec")
	assert.Equal(s.T(), stream["Parent"], "none", "Key 'Parent' has unexpected value in stream P4::Spec")
	assert.Equal(s.T(), stream["Type"], "mainline", "Key 'Type' has unexpected value in stream P4::Spec")
	assert.NotEmpty(s.T(), stream["Description"], "Key 'Description' missing from stream P4::Spec")
	assert.Equal(s.T(), stream["Options"], "allsubmit unlocked toparent fromparent", "Key 'Options' has unexpected value in stream P4::Spec")
	assert.Equal(s.T(), stream["Paths"], []string{"share ..."}, "Key 'Paths' has unexpected value in stream P4::Spec")
	assert.Equal(s.T(), stream["Remapped"], []string{"test/...	test_remap/..."}, "Key 'Remapped' has unexpected value in stream P4::Spec")
	assert.Equal(s.T(), stream["Ignored"], []string{"excluded/..."}, "Key 'Ignored' has unexpected value in stream P4::Spec")
	assert.Equal(s.T(), stream["View"], []string{"//stream/main/... ...", "//stream/main/test/... test_remap/... ## Inline Comment", "-//stream/...excluded/... ...excluded/...", "## New Comment line"}, "Key 'View' has unexpected value in stream P4::Spec")

	// Triggers
	trigger, err := s.p4api.ParseSpec("triggers", TRIGGERSPEC)
	if err != nil {
		s.T().Fatalf("Failed to parse triggers spec: %v", err)
	}

	assert.Equal(s.T(), trigger["Triggers"], []string{"name form-out change \"/some/script\""}, "Key 'Triggers' has unexpected value in triggers P4::Spec")

	// Typemap
	typemap, err := s.p4api.ParseSpec("typemap", TYPEMAPSPEC)
	if err != nil {
		s.T().Fatalf("Failed to parse typemap spec: %v", err)
	}

	assert.Equal(s.T(), typemap["TypeMap"], []string{"+l //....docx"}, "Key 'TypeMap' has unexpected value in typemap P4::Spec")

	// User
	user, err := s.p4api.ParseSpec("user", USERSPEC)
	if err != nil {
		s.T().Fatalf("Failed to parse user spec: %v", err)
	}

	assert.Equal(s.T(), user["User"], "test", "Key 'User' has unexpected value in user P4::Spec")
	assert.Equal(s.T(), user["Type"], "standard", "Key 'Type' has unexpected value in user P4::Spec")
	assert.Equal(s.T(), user["Email"], "test@test", "Key 'Email' has unexpected value in user P4::Spec")
	assert.Equal(s.T(), user["Update"], "2011/01/01 00:00:00", "Key 'Update' has unexpected value in user P4::Spec")
	assert.Equal(s.T(), user["Access"], "2012/01/01 00:00:00", "Key 'Access' has unexpected value in user P4::Spec")
	assert.Equal(s.T(), user["FullName"], "test", "Key 'FullName' has unexpected value in user P4::Spec")
	assert.Equal(s.T(), user["JobView"], "status=open", "Key 'JobView' has unexpected value in user P4::Spec")
	assert.Equal(s.T(), user["Password"], "testpass", "Key 'Password' has unexpected value in user P4::Spec")
	assert.Equal(s.T(), user["Reviews"], []string{"//depot/path/..."}, "Key 'Reviews' has unexpected value in user P4::Spec")

	// Server
	server, err := s.p4api.ParseSpec("server", SERVERSPEC)
	if err != nil {
		s.T().Fatalf("Failed to parse server spec: %v", err)
	}

	assert.Equal(s.T(), server["ServerID"], "418777F0-F7A5-439B-BAFC-E790E7286188", "Key 'ServerID' has unexpected value in server P4::Spec")
	assert.Equal(s.T(), server["Type"], "server", "Key 'Type' has unexpected value in server P4::Spec")
	assert.Equal(s.T(), server["Name"], "Maser", "Key 'Name' has unexpected value in server P4::Spec")
	assert.Equal(s.T(), server["Address"], "1666", "Key 'Address' has unexpected value in server P4::Spec")
	assert.Equal(s.T(), server["Services"], "standard", "Key 'Services' has unexpected value in server P4::Spec")
	assert.NotEmpty(s.T(), server["Description"], "Key 'Description' missing from server P4::Spec")

	// LDAP
	ldap, err := s.p4api.ParseSpec("ldap", LDAPSPEC)
	if err != nil {
		s.T().Fatalf("Failed to parse ldap spec: %v", err)
	}

	assert.Equal(s.T(), ldap["Name"], "myLDAPconfig", "Key 'Name' has unexpected value in ldap P4::Spec")
	assert.Equal(s.T(), ldap["Host"], "openldap.example.com", "Key 'Host' has unexpected value in ldap P4::Spec")
	assert.Equal(s.T(), ldap["Port"], "389", "Key 'Port' has unexpected value in ldap P4::Spec")
	assert.Equal(s.T(), ldap["Encryption"], "tls", "Key 'Encryption' has unexpected value in ldap P4::Spec")
	assert.Equal(s.T(), ldap["BindMethod"], "search", "Key 'BindMethod' has unexpected value in ldap P4::Spec")
	assert.Equal(s.T(), ldap["Options"], "nodowncase nogetattrs norealminusername", "Key 'Options' has unexpected value in ldap P4::Spec")
	assert.Equal(s.T(), ldap["SimplePattern"], "someuserid", "Key 'SimplePattern' has unexpected value in ldap P4::Spec")
	assert.Equal(s.T(), ldap["SearchBaseDN"], "ou=employees,dc=example,dc=com", "Key 'SearchBaseDN' has unexpected value in ldap P4::Spec")
	assert.Equal(s.T(), ldap["SearchFilter"], "(cn=%user%)", "Key 'SearchFilter' has unexpected value in ldap P4::Spec")
	assert.Equal(s.T(), ldap["SearchScope"], "subtree", "Key 'SearchScope' has unexpected value in ldap P4::Spec")
	assert.Equal(s.T(), ldap["GroupSearchScope"], "subtree", "Key 'GroupSearchScope' has unexpected value in ldap P4::Spec")

	// Remote
	remote, err := s.p4api.ParseSpec("remote", REMOTESPEC)
	if err != nil {
		s.T().Fatalf("Failed to parse remote spec: %v", err)
	}

	assert.Equal(s.T(), remote["RemoteID"], "test_remote", "Key 'RemoteID' has unexpected value in remote P4::Spec")
	assert.Equal(s.T(), remote["Address"], "localhost:1666", "Key 'Address' has unexpected value in remote P4::Spec")
	assert.NotEmpty(s.T(), remote["Description"], "Key 'Description' has unexpected value in remote P4::Spec")
	assert.Equal(s.T(), remote["DepotMap"], []string{"//... //remote/test_depot/..."}, "Key 'DepotMap' has unexpected value in remote P4::Spec")

	// Repo
	repo, err := s.p4api.ParseSpec("repo", REPOSPEC)
	if err != nil {
		s.T().Fatalf("Failed to parse repo spec: %v", err)
	}

	assert.Equal(s.T(), repo["Repo"], "//GD1/pizza", "Key 'Repo' has unexpected value in repo P4::Spec")
	assert.Equal(s.T(), repo["Owner"], "test", "Key 'Owner' has unexpected value in repo P4::Spec")
	assert.Equal(s.T(), repo["Created"], "2024/12/18 14:57:16", "Key 'Created' has unexpected value in repo P4::Spec")
	assert.NotEmpty(s.T(), repo["Description"], "Key 'Description' has unexpected value in repo P4::Spec")
	assert.Equal(s.T(), repo["Options"], "lfs", "Key 'Options' has unexpected value in repo P4::Spec")
	assert.Equal(s.T(), repo["GconnMirrorStatus"], "disabled", "Key 'GconnMirrorStatus' has unexpected value in repo P4::Spec")
	assert.Equal(s.T(), repo["GconnMirrorHideFetchUrl"], "false", "Key 'GconnMirrorHideFetchUrl' has unexpected value in repo P4::Spec")

	// HotFiles
	hotfiles, err := s.p4api.ParseSpec("hotfiles", HOTFILESSPEC)
	if err != nil {
		s.T().Fatalf("Failed to parse hotfiles spec: %v", err)
	}

	assert.Equal(s.T(), hotfiles["HotFiles"], []string{"//depot/project1/...", "//depot/project2/... text"}, "Key 'HotFiles' has unexpected value in hotfiles P4::Spec")

	ret, err := s.p4api.Disconnect()
	assert.True(s.T(), ret, "should disconnect")
	assert.Nil(s.T(), err, "should disconnect")
	s.p4api.Close()
}

func (s *PerforceTestSuite) TestServer() {
	assert.NotNil(s.T(), s.p4api, "Failed to create Perforce client")
	_, err := s.p4api.Connect()
	assert.Nil(s.T(), err, "Failed to connect to Perforce server")
	assert.True(s.T(), s.p4api.Connected(), "Failed to connect to Perforce server")

	res, err := s.p4api.ServerUnicode()
	assert.Nil(s.T(), err, "Failed to get server unicode")
	assert.False(s.T(), res, "Server should not be in unicode mode")
	res, err = s.p4api.ServerCaseSensitive()
	assert.Nil(s.T(), err, "Failed to get server case sensitivity")
	assert.False(s.T(), res, "Server should not be in case sensitive mode")

	level, _ := s.p4api.ServerLevel()
	assert.Greater(s.T(), level, 0, "Server level should be non-zero")

	ret, err := s.p4api.Disconnect()
	assert.True(s.T(), ret, "should disconnect")
	assert.Nil(s.T(), err, "should disconnect")
	s.p4api.Close()
}

func (s *PerforceTestSuite) TestOutput() {
	assert.NotNil(s.T(), s.p4api, "Failed to create Perforce client")

	_, err := s.p4api.Connect()
	assert.Nil(s.T(), err, "Failed to connect to Perforce server")
	assert.True(s.T(), s.p4api.Connected(), "Failed to connect to Perforce server")

	s.createClient()

	// Files to create
	files := []string{"foo", "bar", "baz"}

	// Loop through each file and create it
	for _, fn := range files {
		// Construct the filename path
		filepath := fmt.Sprintf("%s.txt", fn)

		// Create and write to the file
		err := os.WriteFile(filepath, []byte("Test\n"), 0644)
		if err != nil {
			s.T().Fatalf("Failed to create file %s: %v", filepath, err)
		}

		// Simulate adding the file to Perforce
		_, _ = s.p4api.Run("add", filepath)
	}

	_, err = s.p4api.RunSubmit("-d", "test")
	require.NoError(s.T(), err, "Failed to submit test")

	// P4MessageSeverity value
	// P4MESSAGE_EMPTY = 0
	// P4MESSAGE_INFO = 1
	// P4MESSAGE_WARN = 2
	// P4MESSAGE_FAILED = 3
	// P4MESSAGE_FATAL = 4

	// Run a 'p4 sync' and ignore the output, then run it again
	// and we should get a 'file(s) up-to-date' message that we
	// want to trap.
	_, _ = s.p4api.Run("sync")
	res, _ := s.p4api.Run("sync")

	// Check warnings array contains the warning as a string
	// assert( !p4.warnings.empty?, "Didn't get a warning!")

	assert.Equal(s.T(), res[0].(P4Message).lines[0].fmt, "File(s) up-to-date.", "Didn't get expected warning")

	// Now check messages array contains the message object

	w := res[0].(P4Message).lines[0]
	assert.Equal(s.T(), w.severity, P4MessageSeverity(2), "Severity was not E_WARN")
	assert.Equal(s.T(), w.code, 554768772, "Got the wrong message ID")

	// Sync to none and then sync to head - check number of info, warning
	// and error messages
	_, _ = s.p4api.Run("sync", "//...#0")
	s.p4api.SetTagged(false)
	res, _ = s.p4api.Run("sync", "//depot...")

	w = res[0].(P4Message).lines[0]
	assert.Equal(s.T(), w.severity, P4MessageSeverity(1), "Severity was not E_INFO")
	assert.Equal(s.T(), 3, len(res), "Wrong number of info messages")

	// test getting an error's dictionary (hash)
	res, _ = s.p4api.Run("dirs", "//this/is/a/path/that/does/not/exist/*")
	errs := res[0].(P4Message)
	assert.Equal(s.T(), errs.severity, P4MessageSeverity(3), "Severity was not E_FAILED")
	assert.Equal(s.T(), 1, len(errs.lines), "Got the wrong number of failed message")
	w = errs.lines[0]

	require.True(s.T(), len(errs.lines) > 0, "Empty dictionary")
	assert.NotEmpty(s.T(), w.code, "No message code present")
	assert.NotEmpty(s.T(), w.fmt, "No message format present")

	ret, err := s.p4api.Disconnect()
	assert.True(s.T(), ret, "should disconnect")
	assert.Nil(s.T(), err, "should disconnect")
	s.p4api.Close()

}

func (s *PerforceTestSuite) TestTrack() {
	assert.NotNil(s.T(), s.p4api, "Failed to create Perforce client")
	_, err := s.p4api.SetTrack(true)
	assert.Nil(s.T(), err, "Failed to set performance tracking")
	assert.True(s.T(), s.p4api.Track(), "Failed to set performance tracking")
	_, err = s.p4api.Connect()
	assert.Nil(s.T(), err, "Failed to connect to Perforce server")
	assert.True(s.T(), s.p4api.Connected(), "Failed to connect to Perforce server")

	assert.Condition(s.T(), func() bool {
		defer func() {
			if r := recover(); r != nil {
				s.T().Logf("Recovered from panic: %v", r)
			}
		}()

		_, _ = s.p4api.SetTrack(false)
		return s.p4api.Track() != false

	}, "Performance tracking cannot be changed")

	assert.True(s.T(), s.p4api.Track(), "Performance tracking cannot be changed")

	// Assert that the track output is not empty
	trackOutput, _ := s.p4api.Run("info")
	assert.IsType(s.T(), P4Track(""), trackOutput[1])
	assert.NotEmpty(s.T(), trackOutput, "No performance tracking reported")

	found := false

	for _, o := range trackOutput {
		if str, ok := o.(P4Track); ok && len(str) >= 3 && str[:3] == "rpc" {
			found = true
			break
		}
	}

	assert.True(s.T(), found, "Failed to report expected performance tracking output")

	ret, err := s.p4api.Disconnect()
	assert.True(s.T(), ret, "should disconnect")
	assert.Nil(s.T(), err, "should disconnect")
	s.p4api.Close()
}

func (s *PerforceTestSuite) TestShelve() {
	assert.NotNil(s.T(), s.p4api, "Failed to create Perforce client")

	// Create test client
	s.createClient()

	// Create the directory "test_files"
	err := os.Mkdir("test_files", 0755)
	if err != nil {
		s.T().Fatalf("Failed to create directory: %v", err)
	}

	// Files to create
	files := []string{"foo", "bar", "baz"}

	// Loop through each file and create it
	for _, fn := range files {
		// Construct the filename path
		filepath := fmt.Sprintf("test_files/%s.txt", fn)

		// Create and write to the file
		err := os.WriteFile(filepath, []byte("This is a test file\n"), 0644)
		if err != nil {
			s.T().Fatalf("Failed to create file %s: %v", filepath, err)
		}

		// Simulate adding the file to Perforce
		_, _ = s.p4api.Run("add", filepath)
	}

	// Check if the files were created and added
	for _, fn := range files {
		filepath := fmt.Sprintf("test_files/%s.txt", fn)
		_, err := os.Stat(filepath)
		assert.False(s.T(), os.IsNotExist(err), fmt.Sprintf("File %s should exist", filepath))
	}

	_, err = s.p4api.RunSubmit("-d", "test")
	require.NoError(s.T(), err, "Failed to submit test")

	_, _ = s.p4api.Run("sync", "#0")
	_, _ = s.p4api.Run("sync")

	// Edit test files
	for _, name := range files {
		filepath := fmt.Sprintf("test_files/%s.txt", name)
		_, _ = s.p4api.Run("edit", filepath)
		file, err := os.OpenFile(filepath, os.O_APPEND|os.O_WRONLY, 0644)
		require.NoError(s.T(), err, fmt.Sprintf("Failed to open file for editing: %s", name))

		_, err = file.WriteString("Change for a shelf\n")
		require.NoError(s.T(), err, fmt.Sprintf("Failed to write to file: %s", name))
		file.Close()
	}

	// Create a pending change
	changeSpec, err := s.p4api.RunFetch("change")
	require.NoError(s.T(), err, "Failed to get change spec")
	changeSpec["Description"] = "My shelf"

	// Shelve the lot
	shelveSpecList, err := s.p4api.RunShelve(changeSpec)
	require.NoError(s.T(), err, "Failed to get shelve spec")
	shelveSpec := shelveSpecList[0]
	changeNum := shelveSpec["change"]

	// Revert local files
	_, _ = s.p4api.Run("revert", "test_files/...")
	results, err := s.p4api.Run("opened")
	require.NoError(s.T(), err, "Failed to run 'opened'")
	require.Len(s.T(), results, 0, "Shouldn't have any open files")

	// Unshelve it again
	_, _ = s.p4api.Run("unshelve", "-s", changeNum.(string), "-f")
	results, err = s.p4api.Run("opened")
	require.NoError(s.T(), err, "Failed to run 'opened'")
	require.Len(s.T(), results, 3, "None or not all files unshelved")

	// And delete the shelve
	_, _ = s.p4api.Run("shelve", "-d", changeNum.(string))
	_, _ = s.p4api.Run("revert", "test_files/...")

	ret, err := s.p4api.Disconnect()
	assert.True(s.T(), ret, "should disconnect")
	assert.Nil(s.T(), err, "should disconnect")
	s.p4api.Close()
}

func (s *PerforceTestSuite) TestStream() {
	assert.NotNil(s.T(), s.p4api, "Failed to create Perforce client")

	_, err := s.p4api.Connect()
	assert.Nil(s.T(), err, "Failed to connect to Perforce server")
	assert.True(s.T(), s.p4api.Connected(), "Failed to connect to Perforce server")

	depotspec, _ := s.p4api.RunFetch("depot", "Stream")

	// Check server_level to ensure that the server support streams.
	level, _ := s.p4api.ServerLevel()
	if level >= 30 && s.p4api.ApiLevel() >= 70 {

		assert.True(s.T(), s.p4api.Streams(), "Streams are not enabled")

		// Create a new streams depot and make sure that it's listed.
		depotspec["Type"] = "stream"
		_, err := s.p4api.RunSave("depot", depotspec)
		assert.NoError(s.T(), err, "Failed to create streams depot")
		depots, err := s.p4api.Run("depots")
		require.NoError(s.T(), err, "Failed to fetch depots")
		require.Len(s.T(), depots, 2, "Streams depot not created")

		// Disable streams
		assert.True(s.T(), s.p4api.ApiLevel() >= 70, "API level (%d) too low", s.p4api.ApiLevel())
		s.p4api.SetStreams(false)
		assert.False(s.T(), s.p4api.Streams(), "Failed to disable streams")

		// Note: as of 2016.1, streams depot is no reason to need the streams
		// tag to include streams depots.
		depots, err = s.p4api.Run("depots")
		require.NoError(s.T(), err, "Failed to fetch depots")
		require.Len(s.T(), depots, 2, "Streams depot not included in depots command")

		// Enable streams and set the api_level < 70
		s.p4api.SetStreams(true)
		assert.True(s.T(), s.p4api.Streams(), "Failed to enable streams")
		oldLevel := s.p4api.ApiLevel()
		s.p4api.SetApiLevel(69)

		assert.True(s.T(), s.p4api.ApiLevel() < 70, "API level (%d) too high", s.p4api.ApiLevel())
		depots, err = s.p4api.Run("depots")
		require.NoError(s.T(), err, "Failed to fetch depots")
		require.Len(s.T(), depots, 2, "Streams depot not included in depots command")

		// reset the level
		s.p4api.SetApiLevel(oldLevel)

		// Fetch a stream from the server, check that
		// an 'extraTag' field (such as 'firmerThanParent' exists, and save
		// the spec
		streamSpec, _ := s.p4api.RunFetch("stream", "//Stream/MAIN")
		streamSpec["Paths"] = []string{"share ... ## Inline comment", "## Newline comment"}
		// assert.Contains(s.T(), streamSpec, "firmerThanParent", "'extraTag' field missing from spec.")
		streamSpec["Type"] = "mainline"
		msg, _ := s.p4api.RunSave("stream", streamSpec)

		assert.Contains(s.T(), msg.String(), "saved", "Failed to create a stream")
		nstreamSpec, _ := s.p4api.RunFetch("stream", "//Stream/MAIN")
		// After save and fetch, Paths should be an array
		paths, ok := nstreamSpec["Paths"].([]string)
		require.True(s.T(), ok, "Paths should be a []string array")
		require.GreaterOrEqual(s.T(), len(paths), 1, "Should have at least 1 path entry")
		assert.Equal(s.T(), "share ... ## Inline comment", paths[0])
		assert.Equal(s.T(), "## Newline comment", paths[1])

	} else {
		fmt.Println("\tTest Skipped: Streams requires a 2011.1 or later Perforce Server and P4API.")
	}
	ret, err := s.p4api.Disconnect()
	assert.True(s.T(), ret, "should disconnect")
	assert.Nil(s.T(), err, "should disconnect")
	s.p4api.Close()
}

func (s *PerforceTestSuite) TestSpecIterator() {
	assert.NotNil(s.T(), s.p4api, "Failed to create Perforce client")

	_, err := s.p4api.Connect()
	assert.Nil(s.T(), err, "Failed to connect to Perforce server")
	assert.True(s.T(), s.p4api.Connected(), "Failed to connect to Perforce server")

	s.createClient()

	label, _ := s.p4api.RunFetch("label", "label1")
	assert.IsTypef(s.T(), Dictionary{}, label, "Expected type %T, but got %T", Dictionary{}, label)
	_, err = s.p4api.RunSave("label", label)
	assert.NoError(s.T(), err, "Failed to save label")

	label, _ = s.p4api.RunFetch("label", "label2")
	assert.IsTypef(s.T(), Dictionary{}, label, "Expected type %T, but got %T", Dictionary{}, label)
	_, err = s.p4api.RunSave("label", label)
	assert.NoError(s.T(), err, "Failed to save label")

	labelsSpec, _ := s.p4api.SpecIterator("labels")
	require.Len(s.T(), labelsSpec, 2, "Unexpected number of labels")

	for _, l := range labelsSpec {
		assert.IsTypef(s.T(), Dictionary{}, l, "Expected type %T, but got %T", Dictionary{}, l)
		if _, exists := l["Label"]; !exists {
			s.T().Errorf("Key '%s' not found in dictionary", "Label")
		}
	}

	labels, _ := s.p4api.SpecIterator("labels", "-e", "label1", "-m1")

	for _, l := range labels {
		assert.IsTypef(s.T(), Dictionary{}, l, "Expected type %T, but got %T", Dictionary{}, l)
		if _, exists := l["Label"]; !exists {
			s.T().Errorf("Key '%s' not found in dictionary", "Label")
		}
	}
	assert.Equal(s.T(), "label1", labels[0]["Label"], "Unexpected label in filtered result")
	require.Len(s.T(), labels, 1, "Unexpected number of labels")

	// 1. Create a branch
	branchSpec, _ := s.p4api.RunFetch("branch", "test_branch")
	branchSpec["View"] = []string{"//depot/src/... //depot/target/... ## Inline comment", "## Newline comment"}
	_, err = s.p4api.RunSave("branch", branchSpec)
	require.NoError(s.T(), err, "Failed to save branch")

	fetchedBranch, _ := s.p4api.RunFetch("branch", "test_branch")
	views, ok := fetchedBranch["View"].([]string)
	require.True(s.T(), ok, "View should be a []string array")
	require.GreaterOrEqual(s.T(), len(views), 1, "Should have at least 1 view entry")
	assert.Equal(s.T(), "//depot/src/... //depot/target/... ## Inline comment", views[0])
	assert.Equal(s.T(), "## Newline comment", views[1])

	// 2. Create a changelist
	changelist, err := s.p4api.RunFetch("change")
	require.NoError(s.T(), err)
	changelist["Description"] = "Test changelist created."
	_, err = s.p4api.RunSave("change", changelist)
	require.NoError(s.T(), err, "Failed to save changelist")

	// 3. Create a job
	jobSpec, err := s.p4api.RunFetch("job")
	require.NoError(s.T(), err)
	jobSpec["Description"] = "Test job created."
	_, err = s.p4api.RunSave("job", jobSpec)
	require.NoError(s.T(), err, "Failed to save job")

	// 4. Create a user with password set as superuser (security=4 requirement).
	const testIterPass = "P4Go!Test99"
	user, err := s.p4api.RunFetch("user", "test_user")
	require.NoError(s.T(), err)
	user["FullName"] = "Test User"
	user["Email"] = "test_user@example.com"
	_, err = s.p4api.RunSave("user", user, "-f")
	require.NoError(s.T(), err, "Failed to save user")
	s.p4api.SetInput(testIterPass, testIterPass)
	_, err = s.p4api.Run("passwd", "test_user")
	require.NoError(s.T(), err, "Failed to set initial password for test_user")
	_, err = s.p4api.RunSave("user", user, "-f")
	require.NoError(s.T(), err, "Failed to clear password-reset flag for test_user")

	// Login as test_user via a separate connection. Changing the user on a live
	// P4API connection does not reset the session-level auth state at security=4;
	// a fresh connection ensures test_user authenticates cleanly. The resulting
	// ticket is written to the per-test ticket file alongside the superuser ticket.
	p4test := New()
	_, _ = p4test.SetCharset("none")
	p4test.SetPort(s.p4Port)
	p4test.SetUser("test_user")
	p4test.SetPassword(testIterPass)
	_, err = p4test.Connect()
	require.NoError(s.T(), err, "Failed to connect as test_user")
	defer p4test.Close()
	defer p4test.Disconnect()
	_, err = p4test.RunLogin()
	require.NoError(s.T(), err, "Failed to login as test_user")

	// 5. Create a group
	groupSpec, _ := s.p4api.RunFetch("group", "TestGroup")
	groupSpec["Users"] = []string{"user1"}
	_, err = s.p4api.RunSave("group", groupSpec)
	require.NoError(s.T(), err, "Failed to save group")

	// 6. Create a depot
	depotSpec, _ := s.p4api.RunFetch("depot", "test_depot")
	depotSpec["Type"] = "local"
	depotSpec["Description"] = "Test depot created."
	depotSpec["Map"] = "test_depot/..."
	_, err = s.p4api.RunSave("depot", depotSpec)
	require.NoError(s.T(), err, "Failed to save depot")

	// 7. Create a server
	serverSpec, _ := s.p4api.RunFetch("server", "test_server")
	serverSpec["Type"] = "server"
	serverSpec["Name"] = "myserver"
	serverSpec["Description"] = "Test server created."
	_, err = s.p4api.RunSave("server", serverSpec)
	require.NoError(s.T(), err, "Failed to save server")

	// 8. Create LDAP configuration
	ldapSpec, _ := s.p4api.RunFetch("ldap", "test_ldap")
	ldapSpec["Host"] = "ldap.example.com"
	ldapSpec["Port"] = "389"
	ldapSpec["BindMethod"] = "search"
	ldapSpec["SearchFilter"] = "(uid=test_user)"
	ldapSpec["SearchBaseDN"] = "ou=employees,dc=example,dc=com"
	ldapSpec["Owners"] = "test_user"
	_, err = s.p4api.RunSave("ldap", ldapSpec)
	require.NoError(s.T(), err, "Failed to save ldap")

	// 9. Create a remote
	remoteSpec, _ := s.p4api.RunFetch("remote", "test_remote")
	remoteSpec["Address"] = "localhost:1666"
	remoteSpec["Description"] = "Test remote created."
	remoteSpec["DepotMap"] = "//... //remote/test_depot/..."
	_, err = s.p4api.RunSave("remote", remoteSpec)
	require.NoError(s.T(), err, "Failed to save remote")

	// 10. Create a protection
	protectSpec, _ := s.p4api.RunFetch("protect")
	protectSpec["Protections"] = []string{"super user " + s.p4api.User() + " * //...", "super user test_user * //..."}
	_, err = s.p4api.RunSave("protect", protectSpec)
	require.NoError(s.T(), err, "Failed to save protection")

	// 11. Create a repo
	depotSpec, _ = s.p4api.RunFetch("depot", "-t", "graph", "GD1")
	_, err = s.p4api.RunSave("depot", depotSpec)
	require.NoError(s.T(), err, "Failed to save graph depot")
	repoSpec, _ := s.p4api.RunFetch("repo", "//GD1/pizza")
	_, err = s.p4api.RunSave("repo", repoSpec)
	require.NoError(s.T(), err, "Failed to save repo")

	// 12. Create a stream
	s.p4api.SetStreams(true)
	depotspec, _ := s.p4api.RunFetch("depot", "Stream")
	depotspec["Type"] = "stream"
	_, err = s.p4api.RunSave("depot", depotspec)
	require.NoError(s.T(), err, "Failed to save stream depot")
	streamSpec, _ := s.p4api.RunFetch("stream", "//Stream/MAIN")
	streamSpec["Paths"] = []string{"share ... ## Inline comment", "## Newline comment"}
	streamSpec["Type"] = "mainline"
	_, err = s.p4api.RunSave("stream", streamSpec)
	require.NoError(s.T(), err, "Failed to save stream")

	// Ensure that the iterator does not raise an exception for all known specs
	// (except Streams, which for some reason does generate a warning...)

	for _, e := range []string{
		"clients",
		"labels",
		"branches",
		"changes",
		"streams",
		"jobs",
		"users",
		"groups",
		"depots",
		"servers",
		"ldaps",
		"remotes",
		"repos"} {
		if res, err := s.p4api.SpecIterator(e); err != nil {
			s.T().Errorf("%v not a known spec for iteration", err)
		} else {
			assert.Greater(s.T(), len(res), 0, "Unexpected number of specs %s", e)
		}
	}

	for _, e := range []string{"test", "nonexistent_spec"} {
		if _, err := s.p4api.SpecIterator(e); err == nil {
			s.T().Errorf("%v is a known spec for iteration", err)
		}
	}

	// Set up the client
	clientSpec, _ := s.p4api.RunFetch("client")
	_, err = s.p4api.RunSave("client", clientSpec)
	require.NoError(s.T(), err, "Failed to save client")

	// Add a test file
	filepath := "testfile.txt"

	// Create and write to the file
	err = os.WriteFile(filepath, []byte("This is a test file\n"), 0644)
	if err != nil {
		s.T().Fatalf("Failed to create file %s: %v", filepath, err)
	}

	// Simulate adding the file to Perforce
	_, _ = s.p4api.Run("add", filepath)

	changeSpec, _ := s.p4api.RunFetch("change")
	changeSpec["Description"] = "Add some test files\n"

	_, err = s.p4api.RunSubmit(changeSpec)
	assert.NoError(s.T(), err, "Failed to submit test")

	_, _ = s.p4api.Run("attribute", "-f", "-n", "test_tag_4", "-v", "set", "//depot/testfile.txt")

	// Confirm that attribute with number at the end gets converted to array
	// file := s.p4api.Run("fstat", "-Oa", "//depot/...")
	// fmt.Println("file", file)

	// res := file[0].(Dictionary)

	// if reflect.TypeOf(res["attr-test_tag_"]).Kind() != reflect.Slice {
	// 	s.T().Errorf("Expected file[0][\"attr-test_tag_\"] to be of type Array, but got %v", reflect.TypeOf(res["attr-test_tag_"]).Kind())
	// }

	// assert_kind_of(Array, file[0]["attr-test_tag_"])

	// Disable array conversion
	// p4.set_array_conversion = false

	// file = p4.run("fstat", "-Oa", "//depot/...")
	// assert_kind_of(String , file[0]["attr-test_tag_4"])

	ret, err := s.p4api.Disconnect()
	assert.True(s.T(), ret, "should disconnect")
	assert.Nil(s.T(), err, "should disconnect")
	s.p4api.Close()
}

func (s *PerforceTestSuite) TestUnload() {
	assert.NotNil(s.T(), s.p4api, "Failed to create Perforce client")

	_, err := s.p4api.Connect()
	assert.Nil(s.T(), err, "Failed to connect to Perforce server")
	assert.True(s.T(), s.p4api.Connected(), "Failed to connect to Perforce server")

	old_client := s.p4api.Client()
	level, _ := s.p4api.ServerLevel()
	if level >= 33 {
		// Create our test workspace
		s.createClient()

		// Create an unload depot
		depotSpec, err := s.p4api.RunFetch("depot", "unload_depot")

		if err != nil {
			fmt.Println("Failed to fetch depot spec: ", err)
			if pErr, ok := err.(*P4Message); ok {
				fmt.Println("Failed to fetch depot spec:--", pErr)
			}
		}

		depotSpec["Type"] = "unload"
		_, err = s.p4api.RunSave("depot", depotSpec)
		assert.NoError(s.T(), err, "Failed to create unload depot")

		// Ensure that the client is created
		clients, _ := s.p4api.Run("clients", "-e", s.p4api.Client())
		require.Len(s.T(), clients, 1, "Unexpected number of client workspaces.")

		// Add some files to the depot so we have something to work with
		err = os.Mkdir("test_files", 0755)
		if err != nil {
			s.T().Fatalf("Failed to create directory: %v", err)
		}

		// Files to create
		files := []string{"foo", "bar", "baz"}

		// Loop through each file and create it
		for _, fn := range files {
			// Construct the filename path
			filepath := fmt.Sprintf("test_files/%s.txt", fn)

			// Create and write to the file
			err := os.WriteFile(filepath, []byte("This is a test file\n"), 0644)
			if err != nil {
				s.T().Fatalf("Failed to create file %s: %v", filepath, err)
			}

			// Simulate adding the file to Perforce
			_, _ = s.p4api.Run("add", filepath)
		}

		_, err = s.p4api.RunSubmit("-d", "test")
		require.NoError(s.T(), err, "Failed to submit test")

		sync, _ := s.p4api.Run("have")
		assert.Greater(s.T(), len(sync), 0, "Have list was empty!")

		// Unload the client workspace and check it was successful\
		_, _ = s.p4api.Run("unload", "-c", s.p4api.Client())
		clients, _ = s.p4api.Run("clients", "-U", "-e", s.p4api.Client())
		assert.Equal(s.T(), 1, len(clients), "Unload depot does not contain unloaded workspace.")

		// Reload the client workspace
		_, _ = s.p4api.Run("reload", "-c", s.p4api.Client())
		clients, _ = s.p4api.Run("clients", "-U", "-e", s.p4api.Client())
		assert.Equal(s.T(), 0, len(clients), "Unload depot does not contain unloaded workspace.")

		have, _ := s.p4api.Run("have")
		assert.Equal(s.T(), len(have), len(sync), "Unexpected number of files sync'd to reloaded workspace.")

	} else {
		fmt.Println("\tTest Skipped: Unload depot requires a 2012.2 or later Perforce Server.")
	}

	s.p4api.SetClient(old_client)

	ret, err := s.p4api.Disconnect()
	assert.True(s.T(), ret, "should disconnect")
	assert.Nil(s.T(), err, "should disconnect")
	s.p4api.Close()
}

func (s *PerforceTestSuite) TestIgnore() {
	assert.NotNil(s.T(), s.p4api, "Failed to create Perforce client")

	// Create .p4ignore file and test.txt file, and add test.txt to .p4ignore
	err := os.WriteFile(".p4ignore", []byte("test.txt\n"), 0644)
	assert.NoError(s.T(), err, "Failed to create .p4ignore file")

	err = os.WriteFile("test.txt", []byte("This is a test file to be ignored by Perforce.\n"), 0644)
	assert.NoError(s.T(), err, "Failed to create test.txt file")

	s.p4api.SetIgnoreFile(".p4ignore")
	assert.Equal(s.T(), ".p4ignore", s.p4api.IgnoreFile(), "Unexpected value for ignore file")
	assert.False(s.T(), s.p4api.Ignored("foo"))
	assert.True(s.T(), s.p4api.Ignored("test.txt"), "test.txt should be ignored according to .p4ignore")
	s.p4api.Close()
}

func (s *PerforceTestSuite) TestGraphDepot() {
	assert.NotNil(s.T(), s.p4api, "Failed to create Perforce client")

	MIN_SERVER_LEVEL := 42
	MIN_API_LEVEL := 81

	_, err := s.p4api.Connect()
	assert.Nil(s.T(), err, "Failed to connect to Perforce server")
	assert.True(s.T(), s.p4api.Connected(), "Failed to connect to Perforce server")

	depotSpec, _ := s.p4api.RunFetch("depot", "GD0")
	level, _ := s.p4api.ServerLevel()
	if level >= MIN_SERVER_LEVEL && s.p4api.ApiLevel() >= MIN_API_LEVEL {
		assert.True(s.T(), s.p4api.Graph(), "Failed to connect to Perforce server")

		// Create a new graph depot and make sure that it's listed.
		existing, _ := s.p4api.Run("depots")
		depotSpec["Type"] = "graph"
		_, err = s.p4api.RunSave("depot", depotSpec)
		assert.NoError(s.T(), err, "Failed to create graph depot")
		depots, _ := s.p4api.Run("depots")
		assert.Equal(s.T(), len(existing)+1, len(depots), "Graph depot not created")

		// Disable graph
		assert.True(s.T(), s.p4api.ApiLevel() >= MIN_API_LEVEL, "API level (%d) too low", s.p4api.ApiLevel())
		s.p4api.SetGraph(false)
		assert.False(s.T(), s.p4api.Graph(), "Failed to disable graph depots")
		depots, _ = s.p4api.Run("depots")
		assert.Equal(s.T(), len(depots), 1, "Graph depot included in depots command")

		// Enable graph and set the api_level < 81
		s.p4api.SetGraph(true)
		assert.True(s.T(), s.p4api.Graph(), "Failed to enable graph depots")
		oldLevel := s.p4api.ApiLevel()
		s.p4api.SetApiLevel(MIN_API_LEVEL - 1)
		assert.True(s.T(), s.p4api.ApiLevel() < MIN_API_LEVEL, "API level (%d) too high", s.p4api.ApiLevel())
		depots, _ = s.p4api.Run("depots")
		assert.Equal(s.T(), len(depots), 1, "Graph depot included in depots command")
		s.p4api.SetApiLevel(oldLevel)

	}
	ret, err := s.p4api.Disconnect()
	assert.True(s.T(), ret, "should disconnect")
	assert.Nil(s.T(), err, "should disconnect")

	_, err = s.p4api.Connect()
	assert.Nil(s.T(), err, "Failed to connect to Perforce server")
	assert.True(s.T(), s.p4api.Connected(), "Failed to connect to Perforce server")
	level, _ = s.p4api.ServerLevel()
	if level >= MIN_SERVER_LEVEL && s.p4api.ApiLevel() >= MIN_API_LEVEL {
		repos, _ := s.p4api.Run("repos")
		assert.Equal(s.T(), len(repos), 0, "Failed to get repos list")
	}
	ret, err = s.p4api.Disconnect()
	assert.True(s.T(), ret, "should disconnect")
	assert.Nil(s.T(), err, "should disconnect")

	// Repos tests
	_, err = s.p4api.Connect()
	assert.Nil(s.T(), err, "Failed to connect to Perforce server")
	assert.True(s.T(), s.p4api.Connected(), "Failed to connect to Perforce server")
	level, _ = s.p4api.ServerLevel()
	if level < MIN_SERVER_LEVEL || s.p4api.ApiLevel() < MIN_API_LEVEL {
		fmt.Println("Skipping test, server or api level is too low")
	} else {
		depotSpec, _ = s.p4api.RunFetch("depot", "-t", "graph", "GD1")
		_, err = s.p4api.RunSave("depot", depotSpec)
		assert.NoError(s.T(), err, "Failed to save graph depot")

		// create some users: u_dev, u_useless
		userSpec, _ := s.p4api.RunFetch("user", "u_dev")
		_, err = s.p4api.RunSave("user", userSpec, "-f")
		assert.NoError(s.T(), err, "Failed to save user")

		userSpec, _ = s.p4api.RunFetch("user", "u_useless")
		_, err = s.p4api.RunSave("user", userSpec, "-f")
		assert.NoError(s.T(), err, "Failed to save user")

		// set GD1 permissions: read acces for u_useless, create-repo for u_dev
		_, _ = s.p4api.Run("grant-permission", "-d", "GD1", "-p", "read", "-u", "u_useless")
		_, _ = s.p4api.Run("grant-permission", "-d", "GD1", "-p", "write-all", "-u", "u_dev")
		_, _ = s.p4api.Run("grant-permission", "-d", "GD1", "-p", "create-repo", "-u", "u_dev")

		perms, _ := s.p4api.Run("show-permission", "-d", "GD1")
		// just make sure there are 4, the original owner permission and the 3 we just set
		assert.Equal(s.T(), 4, len(perms), "Wrong number of permissions: %d", perms)

		// create a repo, leave permissions the defaults
		repoSpec, _ := s.p4api.RunFetch("repo", "//GD1/pizza")
		_, err = s.p4api.RunSave("repo", repoSpec)
		assert.NoError(s.T(), err, "Failed to save repo")
		repos, _ := s.p4api.Run("repos")
		assert.Equal(s.T(), 1, len(repos), "Wrong number of repos: : %d", len(repos))

		// check default permissions (5, original 4 from depot plus owner of repo)
		perms, _ = s.p4api.Run("show-permission", "-n", "//GD1/pizza")
		assert.Equal(s.T(), 5, len(perms), "Wrong number of permissions: %d", len(perms))

		// add one
		_, _ = s.p4api.Run("grant-permission", "-n", "//GD1/pizza", "-p", "write-ref", "-u", "u_useless")
		perms, _ = s.p4api.Run("show-permission", "-n", "//GD1/pizza")
		assert.Equal(s.T(), 6, len(perms), "Wrong number of permissions: %d", len(perms))

		// revoke it
		_, _ = s.p4api.Run("revoke-permission", "-n", "//GD1/pizza", "-p", "write-ref", "-u", "u_useless")
		perms, _ = s.p4api.Run("show-permission", "-n", "//GD1/pizza")
		assert.Equal(s.T(), 5, len(perms), "Wrong number of permissions: %d", len(perms))

		// check various users
		// return value is "none" or the permission we asked about
		perms, _ = s.p4api.Run("check-permission", "-n", "//GD1/pizza", "-p", "write-ref", "-u", "u_dev")
		assert.NotEqual(s.T(), perms[0].(Dictionary)["perm"], "none", "Wrong check-permission result")
		perms, _ = s.p4api.Run("check-permission", "-n", "//GD1/pizza", "-p", "write-ref", "-u", "u_useless")
		assert.Equal(s.T(), perms[0].(Dictionary)["perm0"], "none", "Wrong check-permission result")

		// make a branch (reference) restriction, only the current user can submit
		me := s.p4api.User()
		_, _ = s.p4api.Run("grant-permission", "-n", "//GD1/pizza", "-u", me, "-p", "restricted-ref", "-r",
			"refs/heads/master")

		// now check if u_dev can write-ref to that specific branch
		perms, _ = s.p4api.Run("check-permission", "-n", "//GD1/pizza", "-r", "refs/heads/master", "-p", "write-ref", "-u", "u_dev")
		assert.Equal(s.T(), perms[0].(Dictionary)["perm0"], "none", "Wrong check-permission result")

		// also check that u_dev can write to another random ref
		perms, _ = s.p4api.Run("check-permission", "-n", "//GD1/pizza", "-r", "refs/heads/delicious", "-p", "write-ref", "-u", "u_dev")
		assert.NotEqual(s.T(), perms[0].(Dictionary)["perm0"], "none", "Wrong check-permission result")
	}

	ret, err = s.p4api.Disconnect()
	assert.True(s.T(), ret, "should disconnect")
	assert.Nil(s.T(), err, "should disconnect")
	s.p4api.Close()
}

func (s *PerforceTestSuite) TestEvilTwin() {
	assert.NotNil(s.T(), s.p4api, "Failed to create Perforce client")
	_, err := s.p4api.Connect()
	assert.Nil(s.T(), err, "Failed to connect to Perforce server")
	assert.True(s.T(), s.p4api.Connected(), "Failed to connect to Perforce server")

	// Prep workspace
	clientSpec, _ := s.p4api.RunFetch("client")
	clientSpec["Root"] = s.clientRoot
	clientSpec["Description"] = "Test client\n"
	_, err = s.p4api.RunSave("client", clientSpec)
	assert.NoError(s.T(), err, "Failed to save client")
	err = os.Mkdir("A", 0755)
	if err != nil {
		s.T().Fatalf("Failed to create directory: %v", err)
	}

	// Adding
	filepath := "A/fileA"
	err = os.WriteFile(filepath, []byte("Original content\n"), 0644)
	if err != nil {
		s.T().Fatalf("Failed to create file %s: %v", filepath, err)
	}

	_, _ = s.p4api.Run("add", filepath)
	_, err = s.p4api.RunSubmit("-d", "adding fileA")
	assert.NoError(s.T(), err, "Failed to submit")

	// Branching
	branchSpec, _ := s.p4api.RunFetch("branch", "-o", "evil-twin-test")
	branchSpec["View"] = []string{"//depot/A/... //depot/B/... ## Inline comment", "## Newline comment"}
	_, err = s.p4api.RunSave("branch", branchSpec)
	assert.NoError(s.T(), err, "Failed to save branch")
	fetchedBranch, _ := s.p4api.RunFetch("branch", "evil-twin-test")
	views, ok := fetchedBranch["View"].([]string)
	require.True(s.T(), ok, "View should be a []string array")
	require.GreaterOrEqual(s.T(), len(views), 1, "Should have at least 1 view entry")
	assert.Equal(s.T(), "//depot/A/... //depot/B/... ## Inline comment", views[0])
	assert.Equal(s.T(), "## Newline comment", views[1])

	_, _ = s.p4api.Run("integ", "-b", "evil-twin-test")
	_, err = s.p4api.RunSubmit("-d", "integrating")
	assert.NoError(s.T(), err, "Failed to submit")

	// Moving
	_, _ = s.p4api.Run("edit", "A/fileA")
	_, _ = s.p4api.Run("move", "-f", "A/fileA", "A/fileA1")
	_, err = s.p4api.RunSubmit("-d", "moving")
	assert.NoError(s.T(), err, "Failed to submit")

	// Re-adding origianl
	filepath = "A/fileA"
	err = os.WriteFile(filepath, []byte("Re-added A\n"), 0644)
	if err != nil {
		s.T().Fatalf("Failed to create file %s: %v", filepath, err)
	}

	_, _ = s.p4api.Run("add", filepath)
	_, err = s.p4api.RunSubmit("-d", "re-adding")
	assert.NoError(s.T(), err, "Failed to submit")

	// Second merge
	_, _ = s.p4api.Run("merge", "-b", "evil-twin-test")
	_, err = s.p4api.RunSubmit("-d", "integrating")
	assert.Contains(s.T(), err.Error(), "Submit failed", "Unexpected number of open files")

	ret, err := s.p4api.Disconnect()
	assert.True(s.T(), ret, "should disconnect")
	assert.Nil(s.T(), err, "should disconnect")
	s.p4api.Close()

}

func (s *PerforceTestSuite) TestUnicode() {
	s.enableUnicode()
	assert.NotNil(s.T(), s.p4api, "Failed to create Perforce client")

	// s.p4api.SetEnv("P4CHARSET", "utf-8")

	// return
	// res, err := s.p4api.Connect()
	// res, err = s.p4api.Connect()

	res, err := s.p4api.SetCharset("iso8859-1")
	assert.NoError(s.T(), err, "Failed to set charset")
	assert.True(s.T(), res, "Failed to set charset")

	_, err = s.p4api.Connect()
	assert.Nil(s.T(), err, "Failed to connect to Perforce server")
	assert.True(s.T(), s.p4api.Connected(), "Failed to connect to Perforce server")

	res, err = s.p4api.SetEnv("iso8859", "blas")
	assert.NoError(s.T(), err, "Failed to set charset")
	assert.True(s.T(), res, "Failed to set charset")

	// assert.True(s.T(), s.p4api.ServerUnicode(), "Server should be in unicode mode")
	s.createClient()

	// Add a test file with a £ sign in it. That has the high bit set
	// so we can test it in both iso8859-1 and utf-8

	// Add a test file
	filepath := "unicode.txt"

	// Create and write to the file
	err = os.WriteFile(filepath, []byte("This file cost \xa31\n"), 0644)
	assert.NoError(s.T(), err, "Failed to create file")
	_, _ = s.p4api.Run("add", filepath)
	results, err := s.p4api.Run("opened")
	require.NoError(s.T(), err, "Failed to run 'opened'")
	require.Len(s.T(), results, 1, "There should be only 1 file open")
	_, _ = s.p4api.Run("submit", "-d", "Add unicode test file")
	results, err = s.p4api.Run("opened")
	require.NoError(s.T(), err, "Failed to run 'opened'")
	require.Len(s.T(), results, 0, "There should be no files open")

	// Now remove the file from the workspace, disconnect, switch to
	// utf8, reconnect and resync the file. Then we'll print it and
	// see that the content contains the unicode sequence for the £
	// symbol.

	_, _ = s.p4api.Run("sync", fmt.Sprintf("%s#none", filepath))

	ret, err := s.p4api.Disconnect()
	assert.True(s.T(), ret, "should disconnect")
	assert.Nil(s.T(), err, "should disconnect")

	_, _ = s.p4api.SetCharset("utf8")
	_, err = s.p4api.Connect()
	assert.Nil(s.T(), err, "Failed to connect to Perforce server")
	assert.True(s.T(), s.p4api.Connected(), "Failed to connect to Perforce server")
	_, _ = s.p4api.Run("sync")

	// Read the file
	data, err := os.ReadFile(filepath)
	if err != nil {
		log.Fatalf("Failed to read file: %v", err)
	}

	// Remove trailing newline characters
	buf := strings.TrimSpace(string(data))

	assert.Equal(s.T(), "This file cost £1", buf, "Unicode support broken")

	ret, err = s.p4api.Disconnect()
	assert.True(s.T(), ret, "should disconnect")
	assert.Nil(s.T(), err, "should disconnect")
	s.p4api.Close()
}

/*
############################################
  Start of the test for the handler command
############################################
*/

type NewOutputHandler struct {
	statOutput    []Dictionary
	infoOutput    []string
	messageOutput []P4Message
}

type reportingStatHandler struct {
	NewOutputHandler
}

func (h *reportingStatHandler) HandleStat(dict Dictionary) P4OutputHandlerResult {
	h.statOutput = append(h.statOutput, dict)
	return P4OUTPUTHANDLER_REPORT
}

func (h *NewOutputHandler) HandleStat(dict Dictionary) P4OutputHandlerResult {
	h.statOutput = append(h.statOutput, dict)
	return P4OUTPUTHANDLER_HANDLED
}

func (h *NewOutputHandler) HandleText(info string) P4OutputHandlerResult {
	h.infoOutput = append(h.infoOutput, info)
	return P4OUTPUTHANDLER_REPORT
}

func (h *NewOutputHandler) HandleMessage(msg P4Message) P4OutputHandlerResult {
	h.messageOutput = append(h.messageOutput, msg)
	return P4OUTPUTHANDLER_REPORT
}

func (h *NewOutputHandler) HandleTrack(data string) P4OutputHandlerResult {
	return P4OUTPUTHANDLER_REPORT
}

func (h *NewOutputHandler) HandleSpec(data Dictionary) P4OutputHandlerResult {
	return P4OUTPUTHANDLER_REPORT
}

func (h *NewOutputHandler) HandleBinary(data []byte) P4OutputHandlerResult {
	return P4OUTPUTHANDLER_REPORT
}

func (s *PerforceTestSuite) TestOutputHandler() {
	assert.NotNil(s.T(), s.p4api, "Failed to create Perforce client")

	_, err := s.p4api.Connect()
	assert.Nil(s.T(), err, "Failed to connect to Perforce server")
	assert.True(s.T(), s.p4api.Connected(), "Failed to connect to Perforce server")

	s.createClient()

	// Create the directory "test_files"
	err = os.Mkdir("handler_files", 0755)
	if err != nil {
		s.T().Fatalf("Failed to create directory: %v", err)
	}

	// Files to create
	files := []string{"foo", "bar", "baz"}

	// Loop through each file and create it
	for _, fn := range files {
		// Construct the filename path
		filepath := fmt.Sprintf("handler_files/%s.txt", fn)

		// Create and write to the file
		err := os.WriteFile(filepath, []byte("This is a test file\n"), 0644)
		if err != nil {
			s.T().Fatalf("Failed to create file %s: %v", filepath, err)
		}
		_, _ = s.p4api.Run("add", filepath)
	}

	results, err := s.p4api.Run("opened")
	require.NoError(s.T(), err, "Failed to run 'opened'")
	require.Len(s.T(), results, 3, "Unexpected number of open files")
	change_specs, err := s.p4api.RunFetch("change")

	if err != nil {
		assert.Fail(s.T(), "failed to get change dict")
	}

	assert.IsType(s.T(), Dictionary{}, change_specs, "Change form is not a dict")
	change_specs["Description"] = "Add some test files\n"
	_, err = s.p4api.RunSubmit(change_specs)
	assert.NoError(s.T(), err, "Failed to submit test")

	// Ensure no files are open
	results, err = s.p4api.Run("opened")
	require.NoError(s.T(), err, "Failed to run 'opened'")
	require.Len(s.T(), results, 0, "Shouldn't have any open files")

	// Create an instance of our new output handler
	handler := &NewOutputHandler{}
	s.p4api.SetHandler(handler)

	// Check that the output goes into the Handler object and that the
	// Handler object contains the correct number of files and messages.
	filesResult, _ := s.p4api.Run("files", "handler_files/...")
	assert.Equal(s.T(), 0, len(filesResult), "Does not return empty list")
	assert.Equal(s.T(), len(files), len(handler.statOutput), "Less files than expected")
	assert.Equal(s.T(), 0, len(handler.messageOutput), "Unexpected messages")

	s.p4api.SetHandler(nil)

	ret, err := s.p4api.Disconnect()
	assert.True(s.T(), ret, "should disconnect")
	assert.Nil(s.T(), err, "should disconnect")
	s.p4api.Close()
}

func (s *PerforceTestSuite) TestOutputHandlerReportsTaggedOutput() {
	_, err := s.p4api.Connect()
	require.NoError(s.T(), err)

	handler := &reportingStatHandler{}
	s.p4api.SetHandler(handler)
	results, err := s.p4api.Run("info")
	require.NoError(s.T(), err)
	require.Len(s.T(), handler.statOutput, 1)
	require.Len(s.T(), results, 1)
	require.Equal(s.T(), handler.statOutput[0], results[0])

	s.p4api.SetHandler(nil)
	connected, err := s.p4api.Disconnect()
	require.NoError(s.T(), err)
	require.True(s.T(), connected)
	s.p4api.Close()
}

/*
############################################
  Start of the test for the progress command
############################################
*/

type SubmitP4Progress struct {
	P4Progress
	types     []int
	descs     []string
	totals    []int64
	positions []int64
	fails     []bool
}

func (p *SubmitP4Progress) Init(progress_type int) {
	p.types = append(p.types, progress_type)
}

func (p *SubmitP4Progress) Description(desc string, units int) {
	p.descs = append(p.descs, desc)
}

func (p *SubmitP4Progress) Total(total int64) {
	p.totals = append(p.totals, total)
}

func (p *SubmitP4Progress) Update(position int64) {
	p.positions = append(p.positions, position)
}

func (p *SubmitP4Progress) Done(failed bool) {
	p.fails = append(p.fails, failed)
}

type SyncProgress struct {
	P4Progress
	types     int
	positions int64
	fails     bool
}

func (op *SyncProgress) Init(progress_type int) {
	op.types = progress_type
}

func (op *SyncProgress) Description(desc string, units int) {
	// Do nothing
}

func (op *SyncProgress) Total(total int64) {
	// Do nothing
}

func (op *SyncProgress) Update(position int64) {
	op.positions = position
}

func (op *SyncProgress) Done(failed bool) {
	op.fails = failed
}

type SyncOutput struct {
	P4OutputHandlerResult
	totalFiles []int
	totalSizes []int
}

func (op *SyncOutput) HandleBinary(data []byte) P4OutputHandlerResult {
	return P4OUTPUTHANDLER_REPORT
}

func (op *SyncOutput) HandleSpec(data Dictionary) P4OutputHandlerResult {
	return P4OUTPUTHANDLER_REPORT
}

func (op *SyncOutput) HandleStat(dict Dictionary) P4OutputHandlerResult {
	if totalFileCountStr, ok := dict["totalFileCount"].(string); ok {
		if totalFileCount, err := strconv.Atoi(totalFileCountStr); err == nil {
			op.totalFiles = append(op.totalFiles, totalFileCount)
		} else {
			op.totalFiles = append(op.totalFiles, 0)
		}
	} else {
		op.totalFiles = append(op.totalFiles, 0)
	}
	if sizeStr, ok := dict["totalFileSize"].(string); ok {
		if size, err := strconv.Atoi(sizeStr); err == nil {
			op.totalSizes = append(op.totalSizes, size)
		} else {
			op.totalSizes = append(op.totalSizes, 0)
		}
	} else {
		op.totalSizes = append(op.totalSizes, 0)
	}
	return P4OUTPUTHANDLER_HANDLED
}

func (op *SyncOutput) HandleText(info string) P4OutputHandlerResult {
	return P4OUTPUTHANDLER_REPORT
}

func (op *SyncOutput) HandleMessage(msg P4Message) P4OutputHandlerResult {
	return P4OUTPUTHANDLER_REPORT
}

func (op *SyncOutput) HandleTrack(data string) P4OutputHandlerResult {
	return P4OUTPUTHANDLER_REPORT
}

func (s *PerforceTestSuite) TestProgress() {
	assert.NotNil(s.T(), s.p4api, "Failed to create Perforce client")
	_, err := s.p4api.Connect()
	assert.Nil(s.T(), err, "Failed to connect to Perforce server")
	s.createClient()

	level, _ := s.p4api.ServerLevel()
	if level >= 33 {
		submitProg := &SubmitP4Progress{}
		s.p4api.SetProgress(submitProg)

		// Create the directory "test_files"
		err := os.Mkdir("progress_files", 0755)
		if err != nil {
			s.T().Fatalf("Failed to create directory: %v", err)
		}

		// Loop through each file and create it
		total := 50
		for n := range total {
			// Construct the filename path
			filepath := fmt.Sprintf("progress_files/file%d.txt", n)

			// Create and write to the file
			err := os.WriteFile(filepath, []byte(strings.Repeat("*", 1024)), 0644)
			if err != nil {
				s.T().Fatalf("Failed to create file %s: %v", filepath, err)
			}
			_, _ = s.p4api.Run("add", filepath)
		}

		openedFiles, err := s.p4api.Run("opened")
		require.NoError(s.T(), err, "Failed to fetch opened files")
		require.Len(s.T(), openedFiles, 50, "Unexpected number of open files")
		change_specs, err := s.p4api.RunFetch("change")

		if err != nil {
			assert.Fail(s.T(), "failed to get change dict")
		}

		assert.IsType(s.T(), Dictionary{}, change_specs, "Change form is not a spec")
		change_specs["Description"] = "\nFiles: \n" // Set an empty description, which is usually required
		// Attempt to format the spec
		res, err := s.p4api.FormatSpec("change", change_specs)
		if err != nil {
			assert.Fail(s.T(), "Failed to format spec")
		}
		s.p4api.SetInput(res)
		_, err = s.p4api.Run("submit", "-i")
		assert.NoError(s.T(), err, "Failed to submit test")

		assert.Equal(s.T(), total, len(submitProg.types), "Did not receive %d progress init calls", total)
		assert.Equal(s.T(), total, len(submitProg.descs), "Did not receive %d progress description calls", total)
		assert.Equal(s.T(), total, len(submitProg.totals), "Did not receive %d progress total calls", total)
		assert.Equal(s.T(), total, len(submitProg.positions), "Did not receive %d progress update calls", total)
		assert.Equal(s.T(), total, len(submitProg.fails), "Did not receive %d progress done calls", total)

		// Ensure no files are open and that all files are present in the depot
		results, err := s.p4api.Run("opened")
		require.NoError(s.T(), err, "Failed to run 'opened'")
		require.Len(s.T(), results, 0, "Unexpected number of open files")
		results, err = s.p4api.Run("files", "progress_files/...")
		require.NoError(s.T(), err, "Failed to run 'files'")
		assert.Equal(s.T(), total, len(results), "Does not return empty list")

		// Quiet sync surpressed all info messages prior to 2014.1, so
		// this test will fail against 2012.2 - 2013.3 servers.  Now skip
		// those versions as the behaviour in the server has changed.
		level, _ := s.p4api.ServerLevel()
		if level >= 37 {
			progCallback := &SyncProgress{}
			s.p4api.SetProgress(progCallback)
			opCallback := &SyncOutput{}
			s.p4api.SetHandler(opCallback)

			_, _ = s.p4api.Run("sync", "-f", "-q", "//...")
			assert.Equal(s.T(), int(progCallback.positions), opCallback.totalFiles[0], "Total does not match position %d <> %d", opCallback.totalFiles, progCallback.positions)
			assert.Equal(s.T(), total, int(progCallback.positions), "Total does not match position %d <> %d", total, progCallback.positions)
		}

		s.p4api.SetProgress(nil)

	}
	ret, err := s.p4api.Disconnect()
	assert.True(s.T(), ret, "should disconnect")
	assert.Nil(s.T(), err, "should disconnect")
	s.p4api.Close()
}

/*
############################################
  Start of the test for the trust command
############################################
*/

func (s *PerforceTestSuite) TestTrust() {
	assert.NotNil(s.T(), s.p4api, "Failed to create Perforce client")

	port, teardown := s.setupTrust()
	defer teardown()

	assert.Equal(s.T(), s.p4api.Port(), port, "Should already be set correctly")

	s.testTrustFile()
	s.testDefaultTrust()
	s.p4api.Close()
}

func (s *PerforceTestSuite) setupTrust() (string, func()) {
	// create the ssl dir, needs to be "secure"
	sslDir := s.serverRoot + "/ssl"
	err := os.MkdirAll(sslDir, 0700)
	require.NoError(s.T(), err, "Failed to create SSL directory")

	// launch a p4d process to create a fingerprint file
	cmd := exec.Command("p4d", "-Gc")
	cmd.Env = append(os.Environ(), "P4SSLDIR="+sslDir)
	err = cmd.Run()
	require.NoError(s.T(), err, "Failed to create fingerprints")

	// pick a random port from 1024 -> 65000
	var randPort string
	retries := 10
	for retries > 0 {
		randPort = fmt.Sprintf("ssl:localhost:%d", 1024+rand.Intn(65000-1024))
		// launch a p4d to run trust against
		cmd = exec.Command("p4d", "-p", randPort)
		cmd.Env = append(os.Environ(), "P4SSLDIR="+sslDir)
		err = cmd.Start()
		if err == nil {
			// sleep for a bit (hack)
			time.Sleep(1 * time.Second)
			// nil indicates that the pid is still running
			if cmd.ProcessState == nil || !cmd.ProcessState.Exited() {
				break
			}
		}
		retries--
	}

	require.NotZero(s.T(), retries, "Could not find available port, test will fail")

	// also override the p4 to the ssl port-based p4d
	s.p4api.Close()
	s.p4api = New()
	s.p4api.SetPort(randPort)

	// dont connect, accepting the trust is part of the test

	teardown := func() {
		// send the shutdown signal
		// "Stopping #{@pid}"
		if cmd.Process != nil {
			err = cmd.Process.Kill()
			require.NoError(s.T(), err, "Failed to kill p4d")

			// wait for the process to exit
			// Note: After Kill(), Wait() may return a non-nil error on some platforms
			// (e.g., "signal: killed" on Unix, or an exit status on Windows). This is
			// expected and should not fail the test. We therefore ignore any error here.
			_ = cmd.Wait()
		}
		os.RemoveAll(s.serverRoot)
	}

	return randPort, teardown
}

func (s *PerforceTestSuite) testTrustFile() {
	// set a custom trust file
	trustFile := ".p4trust-test"
	s.p4api.SetTrustFile(trustFile)

	_, err := os.Stat(trustFile)
	assert.True(s.T(), os.IsNotExist(err), "Trust file should not exist")

	retries := 60
	ret, _ := s.p4api.Connect()
	for retries > 0 && !ret {
		time.Sleep(1 * time.Second)
		retries--
		ret, _ = s.p4api.Connect()
	}

	assert.True(s.T(), s.p4api.Connected(), "Failed to connect to Perforce server")

	o, _ := s.p4api.Run("trust", "-y")
	// verify that our file has the fingerprint?
	// see the file is not empty
	assert.Contains(s.T(), o[1].(P4Data), "Added trust for P4PORT")
	fileInfo, err := os.Stat(trustFile)
	assert.NoError(s.T(), err, "Failed to stat trust file")
	assert.True(s.T(), fileInfo.Size() > 0, "Trust file size")

	// final is to just run a command and see that it succeeds
	info, _ := s.p4api.Run("info")
	assert.NotEmpty(s.T(), info, "Info command returned empty result")

	ret, err = s.p4api.Disconnect()
	assert.True(s.T(), ret, "should disconnect")
	assert.Nil(s.T(), err, "should disconnect")
}

func (s *PerforceTestSuite) testDefaultTrust() {
	// verify that we get a "you need to accept" when connecting
	_, err := s.p4api.Connect()
	assert.Nil(s.T(), err, "Failed to connect to Perforce server")
	assert.True(s.T(), s.p4api.Connected(), "Failed to connect to Perforce server")

	info, _ := s.p4api.Run("info")
	assert.NotEmpty(s.T(), info, "Info command returned empty result")

	ret, err := s.p4api.Disconnect()
	assert.True(s.T(), ret, "should disconnect")
	assert.Nil(s.T(), err, "should disconnect")

	// run trust
	_, err = s.p4api.Connect()
	assert.Nil(s.T(), err, "Failed to connect to Perforce server")
	assert.True(s.T(), s.p4api.Connected(), "Failed to connect to Perforce server")

	o, _ := s.p4api.Run("trust", "-y")
	assert.Contains(s.T(), o[0].(P4Data), "Trust already established")

	info, _ = s.p4api.Run("info")
	assert.NotEmpty(s.T(), info, "Info command returned empty result")

	ret, err = s.p4api.Disconnect()
	assert.True(s.T(), ret, "should disconnect")
	assert.Nil(s.T(), err, "should disconnect")
}

/*
############################################
  Start of the test for the sso command
############################################
*/

func (s *PerforceTestSuite) SSOSetup() {
	assert.NotNil(s.T(), s.p4api, "Failed to create Perforce client")

	_, err := s.p4api.Connect()
	assert.Nil(s.T(), err, "Failed to connect to Perforce server")
	assert.True(s.T(), s.p4api.Connected(), "Failed to connect to Perforce server")

	// verify that we get a "you need to accept" when connecting
	triggersSpec, _ := s.p4api.RunFetch("triggers")
	assert.Empty(s.T(), triggersSpec, "Triggers should be empty")
	triggersSpec["Triggers"] = []string{"loginsso auth-check-sso auth pass"}
	msg, _ := s.p4api.RunSave("triggers", triggersSpec)
	assert.Equal(s.T(), "Triggers saved.", msg.String(), "Failed to save triggers")
	fetchedTriggersSpec, _ := s.p4api.RunFetch("triggers")
	// Verify the trigger was saved correctly
	triggers, ok := fetchedTriggersSpec["Triggers"].([]string)
	require.True(s.T(), ok, "Triggers should be a []string array")
	require.Len(s.T(), triggers, 1, "Should have 1 trigger")
	assert.Equal(s.T(), "loginsso auth-check-sso auth pass", triggers[0])

	// Set the log so we dont flood stderr
	res, _ := s.p4api.Run("configure", "set", "P4LOG=log")
	assert.Equal(s.T(), 1, len(res), "Failed to set log")
	assert.Equal(s.T(), Dictionary{"Action": "set", "Name": "P4LOG", "ServerName": "any", "Value": "log"}, res[0])

	ret, err := s.p4api.Disconnect()
	assert.True(s.T(), ret, "should disconnect")
	assert.Nil(s.T(), err, "should disconnect")
	s.p4api.Close()
}

func (s *PerforceTestSuite) SSOTestDefault() {
	assert.NotNil(s.T(), s.p4api, "Failed to create Perforce client")

	_, err := s.p4api.Connect()
	assert.Nil(s.T(), err, "Failed to connect to Perforce server")
	assert.True(s.T(), s.p4api.Connected(), "Failed to connect to Perforce server")

	// assert_equal( nil, p4.loginsso )
	assert.Equal(s.T(), Dictionary{}, s.p4api, "SSO vars should be empty")
	//     begin
	//       p4.run_login( 'Passw0rd' )
	//     rescue P4Exception => e
	//       assert( e.to_s.include?("[Error]: Perforce password (P4PASSWD) invalid or unset."), "Exception thrown: #{e}" )
	//     end
	//     assert_equal( {}, p4.ssovars )

	ret, err := s.p4api.Disconnect()
	assert.True(s.T(), ret, "should disconnect")
	assert.Nil(s.T(), err, "should disconnect")
	s.p4api.Close()
}

func (s *PerforceTestSuite) TestSSO() {
	s.SSOSetup()
}

func (s *PerforceTestSuite) TestRunErrorReturn() {
	// Test for P4GO-66: Verify that FAILED/FATAL messages are returned as errors
	// not just in the results array
	s.p4api = New()
	assert.NotNil(s.T(), s.p4api, "Failed to create Perforce client")

	s.p4api.SetPort(s.p4Port)
	ret, err := s.p4api.Connect()
	assert.True(s.T(), ret, "Failed to connect to Perforce server")
	assert.Nil(s.T(), err, "Failed to connect to Perforce server")

	// Run a command that will fail - trying to sync a non-existent depot path
	// This should return a FAILED message
	results, err := s.p4api.Run("sync", "//non_existent_depot/non_existent_file.txt")

	// Verify that the error is returned as an actual error, not nil
	// This is the fix for P4GO-66 - before the fix, err would be nil
	// and the error would only be in the results array
	assert.Error(s.T(), err, "Expected error to be non-nil for failed command")

	// Verify that results still contain the message for backward compatibility
	assert.NotEmpty(s.T(), results, "Results should still contain the error message")

	// Verify that at least one result is a P4Message with FAILED or FATAL severity
	foundFailedMessage := false
	for _, r := range results {
		if msg, ok := r.(P4Message); ok {
			if msg.Severity() == P4MESSAGE_FAILED || msg.Severity() == P4MESSAGE_FATAL {
				foundFailedMessage = true
				// Verify the error message is part of the joined error
				assert.Contains(s.T(), err.Error(), msg.String(), "Error should contain the message text")
				break
			}
		}
	}
	assert.True(s.T(), foundFailedMessage, "Should have at least one FAILED or FATAL message in results")

	ret, err = s.p4api.Disconnect()
	assert.True(s.T(), ret, "should disconnect")
	assert.Nil(s.T(), err, "should disconnect")
	s.p4api.Close()
}

type minimalResolveHandler struct{}

func (m *minimalResolveHandler) Resolve(md P4MergeData) P4MergeStatus {
	return P4MD_QUIT
}

func (s *PerforceTestSuite) TestResolveHandlerClearThenClose() {
	p4 := New()
	require.NotNil(s.T(), p4, "New() should return a valid P4 instance")
	handler := &minimalResolveHandler{}
	p4.SetResolveHandler(handler)
	p4.SetResolveHandler(nil)
	p4.Close()
}

func (s *PerforceTestSuite) TestEnumStrings() {
	// Test P4MessageSeverity String() method for all values
	assert.Equal(s.T(), "empty", P4MESSAGE_EMPTY.String())
	assert.Equal(s.T(), "info", P4MESSAGE_INFO.String())
	assert.Equal(s.T(), "warn", P4MESSAGE_WARN.String())
	assert.Equal(s.T(), "failed", P4MESSAGE_FAILED.String())
	assert.Equal(s.T(), "fatal", P4MESSAGE_FATAL.String())
	assert.Equal(s.T(), "unknown", P4MessageSeverity(99).String())

	// Test P4OutputHandlerResult String() method for all values
	assert.Equal(s.T(), "report", P4OUTPUTHANDLER_REPORT.String())
	assert.Equal(s.T(), "handled", P4OUTPUTHANDLER_HANDLED.String())
	assert.Equal(s.T(), "cancel", P4OUTPUTHANDLER_CANCEL.String())
	assert.Equal(s.T(), "unknown", P4OutputHandlerResult(99).String())

	// Test P4SSOResult String() method for all values
	assert.Equal(s.T(), "pass", P4SSO_PASS.String())
	assert.Equal(s.T(), "fail", P4SSO_FAIL.String())
	assert.Equal(s.T(), "unset", P4SSO_UNSET.String())
	assert.Equal(s.T(), "exit", P4SSO_EXIT.String())
	assert.Equal(s.T(), "skip", P4SSO_SKIP.String())
	assert.Equal(s.T(), "unknown", P4SSOResult(99).String())
}

func (s *PerforceTestSuite) TestNonServerCoverage() {
	// Test methods that don't require a server connection
	p4 := New()
	require.NotNil(s.T(), p4, "New() should return a valid P4 instance")
	defer p4.Close()

	// Test Identify
	version := p4.Identify()
	assert.True(s.T(), strings.HasPrefix(version, "P4GoClientApi 2026.2 P4API "), "Unexpected Identify string: "+version)

	// Test Tagged/SetTagged
	origTagged := p4.Tagged()
	p4.SetTagged(true)
	assert.True(s.T(), p4.Tagged(), "Tagged should be true after SetTagged(true)")
	p4.SetTagged(false)
	assert.False(s.T(), p4.Tagged(), "Tagged should be false after SetTagged(false)")
	p4.SetTagged(origTagged)

	// Test Debug/SetDebug
	origDebug := p4.Debug()
	p4.SetDebug(3)
	assert.Equal(s.T(), 3, p4.Debug(), "Debug should be 3 after SetDebug(3)")
	p4.SetDebug(origDebug)

	// Test Charset/SetCharset
	_, err := p4.SetCharset("none")
	assert.NoError(s.T(), err, "SetCharset('none') should not error")

	// Test Cwd/SetCwd
	origCwd := p4.Cwd()
	testCwd := "/tmp"
	p4.SetCwd(testCwd)
	assert.Equal(s.T(), testCwd, p4.Cwd(), "Cwd should match SetCwd value")
	p4.SetCwd(origCwd)

	// Test Host/SetHost
	testHost := "testhost"
	p4.SetHost(testHost)
	assert.Equal(s.T(), testHost, p4.Host(), "Host should match SetHost value")

	// Test Language/SetLanguage
	testLang := "en"
	p4.SetLanguage(testLang)
	assert.Equal(s.T(), testLang, p4.Language(), "Language should match SetLanguage value")

	// Test GetP4ConfigFile
	configFile := p4.GetP4ConfigFile()
	assert.IsType(s.T(), "", configFile, "GetP4ConfigFile should return a string")

	// Test SetProtocol
	p4.SetProtocol("tag", "")
	// SetProtocol has no return value

	// Test SetVar
	p4.SetVar("P4TEST", "testvalue")

	// Test Dictionary.ResultType
	dict := Dictionary{}
	assert.Equal(s.T(), P4RESULTTYPE_DICT, dict.ResultType(), "Dictionary.ResultType should be P4RESULTTYPE_DICT")

	// Test P4Message.ResultType
	msg := P4Message{}
	assert.Equal(s.T(), P4RESULTTYPE_MESSAGE, msg.ResultType(), "P4Message.ResultType should be P4RESULTTYPE_MESSAGE")

	// Test P4MessageLine.String
	line := P4MessageLine{
		severity: P4MESSAGE_INFO,
		code:     12345,
		fmt:      "Test message",
	}
	lineStr := line.String()
	assert.NotEmpty(s.T(), lineStr, "P4MessageLine.String should return non-empty string")
}

func (s *PerforceTestSuite) TestMapOperationsCoverage() {
	// Test map operations: NewMap → Insert → String → Clear → re-Insert → TranslateArray
	m := NewMap()
	require.NotNil(s.T(), m, "NewMap should return a valid map")
	defer m.Close()

	// Initially empty
	assert.Empty(s.T(), m.Array(), "New map should have empty array")

	// Insert mapping
	m.Insert("//depot/main/...", "//client/main/...", P4MAP_INCLUDE)
	assert.NotEmpty(s.T(), m.String(), "Map.String should return non-empty after insert")
	assert.Len(s.T(), m.Array(), 1, "Array should have 1 entry after insert")

	// Clear
	m.Clear()
	assert.Empty(s.T(), m.Array(), "Array should be empty after Clear")

	// Re-insert multiple mappings
	m.Insert("//depot/a/...", "//ws/a/...", P4MAP_INCLUDE)
	m.Insert("//depot/b/...", "//ws/b/...", P4MAP_INCLUDE)
	assert.Len(s.T(), m.Array(), 2, "Array should have 2 entries after re-insert")

	// TranslateArray - test with single paths since it takes a string, not []string
	translated1 := m.TranslateArray("//depot/a/file.txt", 0)
	assert.NotEmpty(s.T(), translated1, "TranslateArray should translate path")
	if len(translated1) > 0 {
		assert.Equal(s.T(), "//ws/a/file.txt", translated1[0], "First path should translate correctly")
	}
	translated2 := m.TranslateArray("//depot/b/file.txt", 0)
	assert.NotEmpty(s.T(), translated2, "TranslateArray should translate path")
	if len(translated2) > 0 {
		assert.Equal(s.T(), "//ws/b/file.txt", translated2[0], "Second path should translate correctly")
	}
}

// captureAllHandler implements P4OutputHandler for testing handler callbacks.
// Records all output types: stat, text, binary, message.
// HandleSpec and HandleTrack are no-ops because:
// - HandleSpec: the CallOutputMethod(P4GoSpecData*) bridge is stubbed out in p4goclientuser.cpp
// - HandleTrack: -Ztrack output is collected through results.AddTrack(), not routed to handler
type captureAllHandler struct {
	statOutput    []Dictionary
	textOutput    []string
	binaryOutput  [][]byte
	messageOutput []P4Message
}

func (h *captureAllHandler) HandleStat(dict Dictionary) P4OutputHandlerResult {
	h.statOutput = append(h.statOutput, dict)
	return P4OUTPUTHANDLER_HANDLED
}

func (h *captureAllHandler) HandleText(text string) P4OutputHandlerResult {
	h.textOutput = append(h.textOutput, text)
	return P4OUTPUTHANDLER_HANDLED
}

func (h *captureAllHandler) HandleBinary(data []byte) P4OutputHandlerResult {
	h.binaryOutput = append(h.binaryOutput, data)
	return P4OUTPUTHANDLER_HANDLED
}

func (h *captureAllHandler) HandleMessage(msg P4Message) P4OutputHandlerResult {
	h.messageOutput = append(h.messageOutput, msg)
	return P4OUTPUTHANDLER_HANDLED
}

func (h *captureAllHandler) HandleSpec(_ Dictionary) P4OutputHandlerResult {
	// No-op: dead bridge path (CallOutputMethod stubbed)
	return P4OUTPUTHANDLER_HANDLED
}

func (h *captureAllHandler) HandleTrack(_ string) P4OutputHandlerResult {
	// No-op: track output via results.AddTrack, not handler
	return P4OUTPUTHANDLER_HANDLED
}

func (s *PerforceTestSuite) TestP4MessageFieldsAndRunDelete() {
	assert.NotNil(s.T(), s.p4api, "Failed to create Perforce client")
	_, err := s.p4api.Connect()
	require.NoError(s.T(), err, "Failed to connect to Perforce server")

	s.createClient()

	// Create and delete a label to get a real INFO P4Message
	labelName := fmt.Sprintf("test_label_%d", time.Now().UnixNano())
	labelSpec, err := s.p4api.RunFetch("label", labelName)
	require.NoError(s.T(), err, "Failed to fetch label spec")

	labelSpec["Description"] = "Test label for message validation\n"
	_, err = s.p4api.RunSave("label", labelSpec)
	require.NoError(s.T(), err, "Failed to save label")

	// RunDelete to get INFO message
	msg, err := s.p4api.RunDelete("label", labelName)
	require.NoError(s.T(), err, "Failed to delete label")
	require.NotNil(s.T(), msg, "RunDelete should return a P4Message")

	// Assert P4Message fields
	assert.Equal(s.T(), P4MESSAGE_INFO, msg.Severity(), "Severity should be INFO")
	assert.Greater(s.T(), msg.Count(), 0, "Count should be > 0")
	assert.NotEmpty(s.T(), msg.String(), "String() should be non-empty")
	assert.NotEmpty(s.T(), msg.GetMsgDict(), "GetMsgDict() should be non-empty")
	assert.Equal(s.T(), P4RESULTTYPE_MESSAGE, msg.ResultType(), "ResultType should be P4RESULTTYPE_MESSAGE")

	// Validate bit-field accessors return consistent values
	if msg.Count() > 0 {
		id := msg.Id(0)
		uniqueCode := msg.UniqueCode(0)
		subCode := msg.SubCode(0)
		subsystem := msg.Subsystem(0)
		generic := msg.Generic(0)
		argCount := msg.ArgCount(0)

		// Verify the extracted fields can reconstruct parts of the original ID
		assert.Equal(s.T(), id&0xffff, uniqueCode, "UniqueCode should be low 16 bits of ID")
		assert.Equal(s.T(), id&0x3ff, subCode, "SubCode should be low 10 bits of ID")
		assert.Equal(s.T(), (id>>10)&0x3f, subsystem, "Subsystem should be bits 10-15 of ID")
		assert.Equal(s.T(), (id>>16)&0xff, generic, "Generic should be bits 16-23 of ID")
		assert.Equal(s.T(), (id>>24)&0x0f, argCount, "ArgCount should be bits 24-27 of ID")
		assert.Equal(s.T(), P4MESSAGE_INFO, msg.LineSeverity(0), "LineSeverity should match message Severity")
	}

	ret, err := s.p4api.Disconnect()
	assert.True(s.T(), ret, "should disconnect")
	require.NoError(s.T(), err, "should disconnect")
	s.p4api.Close()
}

func (s *PerforceTestSuite) TestHandlerCallbacksText() {
	assert.NotNil(s.T(), s.p4api, "Failed to create Perforce client")
	_, err := s.p4api.Connect()
	require.NoError(s.T(), err, "Failed to connect to Perforce server")

	s.createClient()

	// Create and submit a text file
	testFile := "handler_test.txt"
	err = os.WriteFile(testFile, []byte("Test content for handler\n"), 0644)
	require.NoError(s.T(), err, "Failed to create file")

	_, _ = s.p4api.Run("add", testFile)
	changeSpec, err := s.p4api.RunFetch("change")
	require.NoError(s.T(), err, "Failed to fetch change")
	changeSpec["Description"] = "Add test file for handler"
	_, err = s.p4api.RunSubmit(changeSpec)
	require.NoError(s.T(), err, "Failed to submit change")

	// Set handler and print the file
	handler := &captureAllHandler{}
	s.p4api.SetHandler(handler)

	_, _ = s.p4api.Run("print", "//depot/"+testFile)

	// Assert textOutput is non-empty
	assert.NotEmpty(s.T(), handler.textOutput, "textOutput should be non-empty after print")

	ret, err := s.p4api.Disconnect()
	assert.True(s.T(), ret, "should disconnect")
	require.NoError(s.T(), err, "should disconnect")
	s.p4api.Close()
}

func (s *PerforceTestSuite) TestHandlerCallbacksBinary() {
	assert.NotNil(s.T(), s.p4api, "Failed to create Perforce client")
	_, err := s.p4api.Connect()
	require.NoError(s.T(), err, "Failed to connect to Perforce server")

	s.createClient()

	// Create and submit a binary file
	testFile := "handler_test.bin"
	binaryData := []byte{0x00, 0x01, 0x02, 0xFF, 0xFE, 0xFD}
	err = os.WriteFile(testFile, binaryData, 0644)
	require.NoError(s.T(), err, "Failed to create binary file")

	_, _ = s.p4api.Run("add", "-t", "binary", testFile)
	changeSpec, err := s.p4api.RunFetch("change")
	require.NoError(s.T(), err, "Failed to fetch change")
	changeSpec["Description"] = "Add binary file for handler"
	_, err = s.p4api.RunSubmit(changeSpec)
	require.NoError(s.T(), err, "Failed to submit change")

	// Set handler and print the binary file
	handler := &captureAllHandler{}
	s.p4api.SetHandler(handler)

	_, _ = s.p4api.Run("print", "//depot/"+testFile)

	// Assert binaryOutput is non-empty
	assert.NotEmpty(s.T(), handler.binaryOutput, "binaryOutput should be non-empty after print")

	ret, err := s.p4api.Disconnect()
	assert.True(s.T(), ret, "should disconnect")
	require.NoError(s.T(), err, "should disconnect")
	s.p4api.Close()
}

func (s *PerforceTestSuite) TestPrintStreamWriteTo() {
	assert.NotNil(s.T(), s.p4api, "Failed to create Perforce client")
	_, err := s.p4api.Connect()
	require.NoError(s.T(), err, "Failed to connect to Perforce server")

	s.createClient()

	// Create and submit a binary file. Binary type avoids line-ending
	// translation, so the streamed bytes can be asserted exactly.
	testFile := "print_stream_test.bin"
	content := []byte{0x00, 0x0a, 0x0d, 0x0d, 0x0a, 0x01, 0x02, 0xff, 0xfe, 0xfd}
	err = os.WriteFile(testFile, content, 0644)
	require.NoError(s.T(), err, "Failed to create file")

	_, _ = s.p4api.Run("add", "-t", "binary", testFile)
	changeSpec, err := s.p4api.RunFetch("change")
	require.NoError(s.T(), err, "Failed to fetch change")
	changeSpec["Description"] = "Add test file for PrintStream"
	_, err = s.p4api.RunSubmit(changeSpec)
	require.NoError(s.T(), err, "Failed to submit change")

	// Stream the file straight into a buffer via PrintStream.WriteTo,
	// instead of going through Run()'s buffered results or a handler.
	var buf bytes.Buffer
	n, err := s.p4api.Print("//depot/" + testFile).WriteTo(&buf)
	require.NoError(s.T(), err, "WriteTo should not fail")

	assert.Equal(s.T(), int64(len(content)), n, "WriteTo should report the exact byte count written")
	assert.Equal(s.T(), content, buf.Bytes(), "streamed content should match the submitted file exactly")

	ret, err := s.p4api.Disconnect()
	assert.True(s.T(), ret, "should disconnect")
	require.NoError(s.T(), err, "should disconnect")
	s.p4api.Close()
}

// errWriter is an io.Writer that always fails, used to exercise the path
// from a P4FileBuffer.Write error back through P4API's Error* out-param to
// WriteTo's returned error.
type errWriter struct {
	err error
}

func (w *errWriter) Write(p []byte) (int, error) {
	return 0, w.err
}

func (s *PerforceTestSuite) TestPrintStreamWriteToPropagatesWriterError() {
	assert.NotNil(s.T(), s.p4api, "Failed to create Perforce client")
	_, err := s.p4api.Connect()
	require.NoError(s.T(), err, "Failed to connect to Perforce server")

	s.createClient()

	testFile := "print_stream_error_test.bin"
	content := []byte{0x01, 0x02, 0x03, 0x04}
	err = os.WriteFile(testFile, content, 0644)
	require.NoError(s.T(), err, "Failed to create file")

	_, _ = s.p4api.Run("add", "-t", "binary", testFile)
	changeSpec, err := s.p4api.RunFetch("change")
	require.NoError(s.T(), err, "Failed to fetch change")
	changeSpec["Description"] = "Add test file for PrintStream error path"
	_, err = s.p4api.RunSubmit(changeSpec)
	require.NoError(s.T(), err, "Failed to submit change")

	// A writer that always fails should surface its error through
	// WriteTo, proving the P4FileBuffer error path (Go error ->
	// SetError -> Error* -> Run()'s returned error) actually round-trips.
	wantErr := errors.New("simulated write failure")
	w := &errWriter{err: wantErr}
	n, err := s.p4api.Print("//depot/" + testFile).WriteTo(w)

	require.Error(s.T(), err, "WriteTo should fail when the writer fails")
	assert.Contains(s.T(), err.Error(), wantErr.Error(), "WriteTo's error should carry the writer's error message")
	assert.Equal(s.T(), int64(0), n, "no bytes should be reported written when the first write fails")

	ret, err := s.p4api.Disconnect()
	assert.True(s.T(), ret, "should disconnect")
	require.NoError(s.T(), err, "should disconnect")
	s.p4api.Close()
}

func (s *PerforceTestSuite) TestHandlerCallbacksMessage() {
	assert.NotNil(s.T(), s.p4api, "Failed to create Perforce client")
	_, err := s.p4api.Connect()
	require.NoError(s.T(), err, "Failed to connect to Perforce server")

	s.createClient()

	// Set handler before running a command that generates a message
	handler := &captureAllHandler{}
	s.p4api.SetHandler(handler)

	// Run sync on non-existent path to generate a message
	_, _ = s.p4api.Run("sync", "//nonexistent/...")

	// Assert messageOutput is non-empty
	assert.NotEmpty(s.T(), handler.messageOutput, "messageOutput should be non-empty after sync non-existent")

	ret, err := s.p4api.Disconnect()
	assert.True(s.T(), ret, "should disconnect")
	require.NoError(s.T(), err, "should disconnect")
	s.p4api.Close()
}

func (s *PerforceTestSuite) TestTrackResults() {
	assert.NotNil(s.T(), s.p4api, "Failed to create Perforce client")

	// SetTrack must be called before Connect
	_, err := s.p4api.SetTrack(true)
	require.NoError(s.T(), err, "Failed to set track")
	assert.True(s.T(), s.p4api.Track(), "Track should be true after SetTrack(true)")

	_, err = s.p4api.Connect()
	require.NoError(s.T(), err, "Failed to connect to Perforce server")

	// Run a command and count P4Track results
	results, err := s.p4api.Run("info")
	require.NoError(s.T(), err, "Failed to run info")

	trackCount := 0
	for _, r := range results {
		if _, ok := r.(P4Track); ok {
			trackCount++
		}
	}

	assert.Greater(s.T(), trackCount, 0, "Should have at least one P4Track result when tracking is enabled")

	ret, err := s.p4api.Disconnect()
	assert.True(s.T(), ret, "should disconnect")
	require.NoError(s.T(), err, "should disconnect")
	s.p4api.Close()
}

// countingFileBuffer records how many separate files one registered buffer is
// handed, which is what distinguishes a per-file Release from an end-of-life one.
type countingFileBuffer struct {
	opens  int
	closes int
	data   []byte
}

func (b *countingFileBuffer) Release()                               {}
func (b *countingFileBuffer) Open(name string, m FileOpenMode) error { b.opens++; return nil }
func (b *countingFileBuffer) Write(buf []byte) error {
	b.data = append(b.data, buf...)
	return nil
}
func (b *countingFileBuffer) Read(buf []byte) (int, error) { return 0, nil }
func (b *countingFileBuffer) Close() error                 { b.closes++; return nil }
func (b *countingFileBuffer) SeekTo(offset int64) error    { return nil }
func (b *countingFileBuffer) SizeHint(size int64)          {}

// TestFileBufferReceivesEverySuccessiveTransfer pins that one registered
// P4FileBuffer keeps receiving content for every later command. FileSys calls
// Release() once per transferred file, so treating the first Release() as
// "finished forever" silently drops every transfer after the first while Run()
// still reports success.
func (s *PerforceTestSuite) TestFileBufferReceivesEverySuccessiveTransfer() {
	s.createClient()
	defer s.p4api.Close()

	const firstName = "fb_first.txt"
	const secondName = "fb_second.txt"
	firstBody := "first file contents\n"
	secondBody := "second file contents, deliberately longer\n"

	require.NoError(s.T(), os.WriteFile(firstName, []byte(firstBody), 0644), "failed to write the first file")
	require.NoError(s.T(), os.WriteFile(secondName, []byte(secondBody), 0644), "failed to write the second file")
	_, err := s.p4api.Run("add", "-t", "binary", firstName, secondName)
	require.NoError(s.T(), err, "failed to add the test files")
	_, err = s.p4api.RunSubmit("-d", "file buffer transfer test")
	require.NoError(s.T(), err, "failed to submit the test files")

	buf := &countingFileBuffer{}
	s.p4api.SetFileBuffer(buf)
	defer s.p4api.SetFileBuffer(nil)

	_, err = s.p4api.Run("print", "-o", "-", "//depot/"+firstName)
	require.NoError(s.T(), err, "printing the first file failed")
	require.Equal(s.T(), 1, buf.opens, "the buffer did not receive the first file")
	require.Contains(s.T(), string(buf.data), firstBody, "the first file's content did not reach the buffer")

	_, err = s.p4api.Run("print", "-o", "-", "//depot/"+secondName)
	require.NoError(s.T(), err, "printing the second file failed")

	require.Equal(s.T(), 2, buf.opens,
		"the buffer was not reused for the second transfer; its content was silently discarded")
	require.Contains(s.T(), string(buf.data), secondBody,
		"the second file's content never reached the buffer even though Run() reported success")
}

type flagKeepAlive struct{ stop *bool }

func (k *flagKeepAlive) IsAlive() bool { return !*k.stop }

type stoppingWriter struct {
	n    int64
	stop func()
}

func (w *stoppingWriter) Write(b []byte) (int, error) {
	w.n += int64(len(b))
	w.stop()
	return len(b), nil
}

type stoppingFileBuffer struct {
	opens, closes, releases int
	data                    []byte
	stop                    func()
}

func (b *stoppingFileBuffer) Release()                               { b.releases++ }
func (b *stoppingFileBuffer) Open(name string, m FileOpenMode) error { b.opens++; return nil }
func (b *stoppingFileBuffer) Write(buf []byte) error {
	b.data = append(b.data, buf...)
	if b.stop != nil {
		b.stop()
	}
	return nil
}
func (b *stoppingFileBuffer) Read(buf []byte) (int, error) { return 0, nil }
func (b *stoppingFileBuffer) Close() error                 { b.closes++; return nil }
func (b *stoppingFileBuffer) SeekTo(offset int64) error    { return nil }
func (b *stoppingFileBuffer) SizeHint(size int64)          {}

const cancelledPrintSize = 64 << 20

const cancelledPrintAttempts = 5

func (s *PerforceTestSuite) printUntilCancelled(run func() (int, error)) error {
	s.T().Helper()
	for i := 0; i < cancelledPrintAttempts; i++ {
		got, err := run()
		if err != nil && got < cancelledPrintSize {
			return err
		}
	}
	s.Require().FailNow(fmt.Sprintf("the print was not cancelled before its last byte in %d attempts", cancelledPrintAttempts))
	return nil
}

func (s *PerforceTestSuite) TestCloseAfterACancelledPrintStreamDoesNotCrash() {
	s.createClient()
	s.submitBinaryFile("cancelled_print.bin", cancelledPrintSize)
	p, stop := s.tcpServer()
	defer stop()
	err := s.printUntilCancelled(func() (int, error) {
		stopNow := false
		p.SetBreak(&flagKeepAlive{stop: &stopNow})
		w := &stoppingWriter{stop: func() { stopNow = true }}
		n, err := p.Print("//depot/cancelled_print.bin").WriteTo(w)
		p.SetBreak(nil)
		return int(n), err
	})
	s.Contains(err.Error(), "cancelled")
	p.Close()
	s.Nil(p.handle)
}

func (s *PerforceTestSuite) TestCloseAfterACancelledRunContextPrintStreamDoesNotCrash() {
	s.createClient()
	s.submitBinaryFile("cancelled_ctx_print.bin", cancelledPrintSize)
	p, stop := s.tcpServer()
	defer stop()
	err := s.printUntilCancelled(func() (int, error) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		buf := &stoppingFileBuffer{stop: cancel}
		p.SetFileBuffer(buf)
		_, err := p.RunContext(ctx, "print", "-o", "-", "//depot/cancelled_ctx_print.bin")
		return len(buf.data), err
	})
	s.ErrorIs(err, context.Canceled)
	p.SetFileBuffer(nil)
	p.Close()
	s.Nil(p.handle)
}

func (s *PerforceTestSuite) TestFileBufferAfterACancelledPrintGetsOnlyTheNextFile() {
	s.createClient()
	s.submitBinaryFile("cancelled_then_next.bin", cancelledPrintSize)
	want, err := os.ReadFile("cancelled_then_next.bin")
	s.Require().NoError(err)
	p, stop := s.tcpServer()
	defer stop()
	defer p.Close()
	var buf *stoppingFileBuffer
	s.printUntilCancelled(func() (int, error) {
		stopNow := false
		p.SetBreak(&flagKeepAlive{stop: &stopNow})
		buf = &stoppingFileBuffer{stop: func() { stopNow = true }}
		p.SetFileBuffer(buf)
		_, err := p.Run("print", "-o", "-", "//depot/cancelled_then_next.bin")
		return len(buf.data), err
	})
	s.Equal(1, buf.opens)
	s.Equal(1, buf.releases, "The cancelled transfer was never released")
	p.SetBreak(nil)
	*buf = stoppingFileBuffer{}
	_, err = p.Run("print", "-o", "-", "//depot/cancelled_then_next.bin")
	s.Require().NoError(err)
	s.Equal(1, buf.opens)
	s.Equal(1, buf.releases)
	s.Equal(len(want), len(buf.data))
	s.True(bytes.Equal(want, buf.data), "The second print did not receive exactly the file's content")
	p.SetFileBuffer(nil)
}

type unregisteringFileBuffer struct {
	stoppingFileBuffer
	p *P4
}

func (b *unregisteringFileBuffer) Release() {
	b.releases++
	b.p.SetFileBuffer(nil)
}

func (s *PerforceTestSuite) TestFileBufferRemovedInTheReleaseOfACancelledTransfer() {
	s.createClient()
	s.submitBinaryFile("cancelled_unregister.bin", cancelledPrintSize)
	p, stop := s.tcpServer()
	defer stop()
	defer p.Close()
	var buf *unregisteringFileBuffer
	s.printUntilCancelled(func() (int, error) {
		stopNow := false
		p.SetBreak(&flagKeepAlive{stop: &stopNow})
		buf = &unregisteringFileBuffer{p: p}
		buf.stop = func() { stopNow = true }
		p.SetFileBuffer(buf)
		_, err := p.Run("print", "-o", "-", "//depot/cancelled_unregister.bin")
		return len(buf.data), err
	})
	s.Equal(1, buf.releases)
	p.SetBreak(nil)
	_, err := p.Run("depots")
	s.NoError(err)
}

// TestP4MessageStringNilSafe pins P4Message.String() against a nil receiver.
// Several Run* helpers (RunPassword, RunSave, RunDelete) return a nil
// *P4Message alongside a non-nil error on failure; calling .String() on that
// result without checking the error first must not panic.
func TestP4MessageStringNilSafe(t *testing.T) {
	var msg *P4Message
	assert.Equal(t, "", msg.String())
}

func TestPerforceTestSuite(t *testing.T) {
	suite.Run(t, new(PerforceTestSuite))
}

func TestEmptyP4APIErrorIsIgnored(t *testing.T) {
	assert.False(t, hasP4Error(P4MESSAGE_EMPTY))
	assert.True(t, hasP4Error(P4MESSAGE_FAILED))
}

func TestTrustFileUsesP4TrustEnvironment(t *testing.T) {
	trustFile := filepath.Join(t.TempDir(), "trust")
	ticketFile := filepath.Join(t.TempDir(), "tickets")
	t.Setenv("P4TRUST", trustFile)
	t.Setenv("P4TICKETS", ticketFile)

	p4 := New()
	t.Cleanup(p4.Close)

	assert.Equal(t, trustFile, p4.TrustFile())
}

// ---- P4GO-111: P4Map case sensitivity ----

func TestP4MapCaseSensitiveRejectsWrongCase(t *testing.T) {
	m := NewMap()
	defer m.Close()
	m.SetCaseSensitivity(P4MAP_CASE_SENSITIVE)
	m.Insert("//Depot/...", "//Client/...", P4MAP_INCLUDE)

	require.Equal(t, "//Client/File.txt", m.Translate("//Depot/File.txt", P4MAP_LEFT_RIGHT))
	require.Empty(t, m.Translate("//depot/File.txt", P4MAP_LEFT_RIGHT))
}

func TestP4MapCaseInsensitiveMatchesWrongCase(t *testing.T) {
	m := NewMap()
	defer m.Close()
	m.SetCaseSensitivity(P4MAP_CASE_INSENSITIVE)
	m.Insert("//Depot/...", "//Client/...", P4MAP_INCLUDE)

	require.Equal(t, "//Client/File.txt", m.Translate("//depot/File.txt", P4MAP_LEFT_RIGHT))
}

func TestP4MapReversePreservesCaseSensitivity(t *testing.T) {
	m := NewMap()
	defer m.Close()
	m.SetCaseSensitivity(P4MAP_CASE_SENSITIVE)
	m.Insert("//Depot/...", "//Client/...", P4MAP_INCLUDE)
	m.Reverse()

	require.Equal(t, "//Depot/File.txt", m.Translate("//Client/File.txt", P4MAP_LEFT_RIGHT))
	require.Empty(t, m.Translate("//client/File.txt", P4MAP_LEFT_RIGHT))
}

func TestJoinMapPreservesCaseSensitivity(t *testing.T) {
	a := NewMap()
	defer a.Close()
	a.SetCaseSensitivity(P4MAP_CASE_SENSITIVE)
	a.Insert("//Depot/...", "//Client/...", P4MAP_INCLUDE)

	b := NewMap()
	defer b.Close()
	b.SetCaseSensitivity(P4MAP_CASE_SENSITIVE)
	b.Insert("//Client/...", "/Workspace/...", P4MAP_INCLUDE)

	j := JoinMap(a, b)
	require.NotNil(t, j)
	defer j.Close()

	require.Equal(t, "/Workspace/File.txt", j.Translate("//Depot/File.txt", P4MAP_LEFT_RIGHT))
	require.Empty(t, j.Translate("//depot/File.txt", P4MAP_LEFT_RIGHT))
}

func joinThenReverse(t *testing.T, left, right *P4Map) *P4Map {
	left.Insert("//Depot/...", "//Client/...", P4MAP_INCLUDE)
	right.Insert("//Client/...", "//Workspace/...", P4MAP_INCLUDE)
	j := JoinMap(left, right)
	require.NotNil(t, j)
	j.Reverse()
	return j
}

func TestJoinMapFollowsTheLeftMapThroughReverse(t *testing.T) {
	for _, tc := range []struct {
		name        string
		left        P4MapCaseSensitivity
		right       *P4MapCaseSensitivity
		wrongCaseOK bool
	}{
		{"sensitive left, insensitive right", P4MAP_CASE_SENSITIVE, &[]P4MapCaseSensitivity{P4MAP_CASE_INSENSITIVE}[0], false},
		{"insensitive left, sensitive right", P4MAP_CASE_INSENSITIVE, &[]P4MapCaseSensitivity{P4MAP_CASE_SENSITIVE}[0], true},
		{"sensitive left, unset right", P4MAP_CASE_SENSITIVE, nil, false},
		{"insensitive left, unset right", P4MAP_CASE_INSENSITIVE, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			left := NewMap()
			defer left.Close()
			left.SetCaseSensitivity(tc.left)
			right := NewMap()
			defer right.Close()
			if tc.right != nil {
				right.SetCaseSensitivity(*tc.right)
			}
			j := joinThenReverse(t, left, right)
			defer j.Close()
			require.Equal(t, "//Depot/File.txt", j.Translate("//Workspace/File.txt", P4MAP_LEFT_RIGHT))
			if tc.wrongCaseOK {
				require.Equal(t, "//Depot/File.txt", j.Translate("//workspace/File.txt", P4MAP_LEFT_RIGHT))
			} else {
				require.Empty(t, j.Translate("//workspace/File.txt", P4MAP_LEFT_RIGHT))
			}
		})
	}
}

func TestP4MapCloseIsIdempotentAndClosedMapIsInert(t *testing.T) {
	m := NewMap()
	m.SetCaseSensitivity(P4MAP_CASE_SENSITIVE)
	m.Insert("//depot/...", "//client/...", P4MAP_INCLUDE)

	m.Close()
	m.Close() // second Close must not crash

	require.Zero(t, m.Count())
	require.Empty(t, m.Translate("//depot/f.txt", P4MAP_LEFT_RIGHT))
	require.Empty(t, m.Array())
	require.Empty(t, m.Lhs(0))
	require.Empty(t, m.Rhs(0))
	m.Insert("//a/...", "//b/...", P4MAP_INCLUDE)
	m.Clear()
	m.Reverse()
	m.SetCaseSensitivity(P4MAP_CASE_INSENSITIVE)
	require.Nil(t, JoinMap(m, m))
}

const (
	lifetimeChildEnv = "P4GO_LIFETIME_CHILD"
	lifetimeChildOK  = "P4GO_CHILD_COMPLETED"
)

type closeProbeSSOHandler struct{}

func (h *closeProbeSSOHandler) Authorize(vars Dictionary, maxLength int) (P4SSOResult, string) {
	return P4SSO_PASS, "token"
}

// runLifetimeChild re-runs one test in a child process. The defects these
// tests pin are native faults, so they take the whole process down rather
// than failing an assertion; the parent inspects the child's exit instead.
func runLifetimeChild(t *testing.T, testName string) {
	t.Helper()

	exe, err := os.Executable()
	require.NoError(t, err, "cannot locate the test binary")

	cmd := exec.Command(exe, "-test.run", "^"+testName+"$")
	cmd.Env = append(os.Environ(), lifetimeChildEnv+"=1")
	out, err := cmd.CombinedOutput()
	text := strings.TrimSpace(string(out))

	require.NoError(t, err, "%s crashed the child process: %s", testName, text)
	require.Contains(t, text, lifetimeChildOK,
		"%s child exited without reaching the end of the test", testName)
}

func TestSSOHandlerSurvivesClose(t *testing.T) {
	if os.Getenv(lifetimeChildEnv) != "1" {
		runLifetimeChild(t, "TestSSOHandlerSurvivesClose")
		return
	}

	p4 := New()
	p4.SetSSOHandler(&closeProbeSSOHandler{})
	require.NotNil(t, p4.ssohandle, "the SSO handler was never attached, so Close() is not under test")

	p4.Close()

	require.Nil(t, p4.ssohandle, "Close() left a freed SSO handle behind")
	fmt.Println(lifetimeChildOK)
}

func TestCloseIsIdempotent(t *testing.T) {
	if os.Getenv(lifetimeChildEnv) != "1" {
		runLifetimeChild(t, "TestCloseIsIdempotent")
		return
	}

	p4 := New()
	p4.SetSSOHandler(&closeProbeSSOHandler{})
	p4.SetProgress(&SubmitP4Progress{})

	p4.Close()
	p4.Close()

	fmt.Println(lifetimeChildOK)
}

func TestSetInputBytesRejectsInputTooLargeForP4API(t *testing.T) {
	const rpcLimit = 0x1FFFFFFF
	require.NoError(t, checkInputLength(0))
	require.NoError(t, checkInputLength(rpcLimit-1))
	require.Error(t, checkInputLength(rpcLimit))
	require.Error(t, checkInputLength(0x60000000))
}

func (s *PerforceTestSuite) slowCommandTrigger(cmd string, seconds int) {
	sleep := fmt.Sprintf("sleep %d", seconds)
	if runtime.GOOS == "windows" {
		sleep = fmt.Sprintf("powershell -NoProfile -Command Start-Sleep %d", seconds)
	}
	triggers, err := s.p4api.RunFetch("triggers")
	require.NoError(s.T(), err, "Failed to fetch triggers")
	triggers["Triggers"] = []string{fmt.Sprintf("slow command pre-user-%s \"%s\"", cmd, sleep)}
	_, err = s.p4api.RunSave("triggers", triggers)
	require.NoError(s.T(), err, "Failed to save triggers")
}

func (s *PerforceTestSuite) submitBinaryFile(name string, size int) {
	data := make([]byte, size)
	for i := range data {
		data[i] = byte(i * 7)
	}
	require.NoError(s.T(), os.WriteFile(name, data, 0644), "Failed to create binary file")
	_, err := s.p4api.Run("add", "-t", "binary", name)
	require.NoError(s.T(), err, "Failed to add binary file")
	_, err = s.p4api.RunSubmit("-d", "Add "+name)
	require.NoError(s.T(), err, "Failed to submit binary file")
}

func (s *PerforceTestSuite) connectOverTCP() (*P4, func()) {
	_, err := s.p4api.Disconnect()
	require.NoError(s.T(), err, "Failed to disconnect the rsh connection")

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(s.T(), err, "Failed to find a free port")
	port := listener.Addr().String()
	listener.Close()

	server := exec.Command(s.p4d, "-r", s.serverRoot, "-p", port, "-C1", "-J", "off", "-L", filepath.Join(s.serverRoot, "tcp.log"))
	require.NoError(s.T(), server.Start(), "Failed to start TCP server")

	p := New()
	stop := func() {
		p.Close()
		_ = server.Process.Kill()
		_ = server.Wait()
	}
	_, _ = p.SetCharset("none")
	p.SetPort(port)
	p.SetUser(s.p4api.User())
	p.SetPassword(sbdPass)
	connected := assert.Eventually(s.T(), func() bool {
		_, err := p.Connect()
		return err == nil
	}, 10*time.Second, 100*time.Millisecond, "Failed to connect to TCP server")
	if !connected {
		stop()
		s.T().FailNow()
	}
	_, err = p.RunLogin()
	if err != nil {
		stop()
		require.NoError(s.T(), err, "Failed to log in to TCP server")
	}
	return p, stop
}

func (s *PerforceTestSuite) requireReconnectedAfterCancel(p *P4, what string) {
	require.True(s.T(), p.Connected(), "Not reconnected after "+what)
	_, err := p.ServerLevel()
	require.NoError(s.T(), err, "ServerLevel failed after "+what)
	require.True(s.T(), p.Connected(), "Connection lost again after "+what)
	_, err = p.Run("depots")
	require.NoError(s.T(), err, "Run failed after "+what)
}

type deadlineKeepAlive struct {
	deadline time.Time
	calls    int
}

func (k *deadlineKeepAlive) IsAlive() bool {
	k.calls++
	return time.Now().Before(k.deadline)
}

type cancelOnBinaryHandler struct {
	NewOutputHandler
}

func (h *cancelOnBinaryHandler) HandleBinary(data []byte) P4OutputHandlerResult {
	return P4OUTPUTHANDLER_CANCEL
}

type cancelContextOnBinaryHandler struct {
	NewOutputHandler
	cancel context.CancelFunc
	chunks int
}

func (h *cancelContextOnBinaryHandler) HandleBinary(data []byte) P4OutputHandlerResult {
	h.chunks++
	if h.chunks == 1 {
		h.cancel()
		time.Sleep(200 * time.Millisecond)
	}
	return P4OUTPUTHANDLER_REPORT
}

func (s *PerforceTestSuite) TestRunContextRejectsNilContext() {
	s.createClient()
	var ctx context.Context

	_, err := s.p4api.RunContext(ctx, "depots")

	require.Error(s.T(), err, "RunContext accepted a nil context")
	require.True(s.T(), s.p4api.Connected(), "A nil context broke the connection")
}

func (s *PerforceTestSuite) TestRunContextDoesNotRunWhenAlreadyCancelled() {
	s.createClient()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := s.p4api.RunContext(ctx, "depots")

	require.ErrorIs(s.T(), err, context.Canceled)
	require.True(s.T(), s.p4api.Connected(), "An already cancelled RunContext broke the connection")
}

func (s *PerforceTestSuite) TestRunContextMatchesRunWhenNotCancelled() {
	s.createClient()

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	want, err := s.p4api.Run("depots")
	require.NoError(s.T(), err, "Run failed")
	got, err := s.p4api.RunContext(ctx, "depots")
	require.NoError(s.T(), err, "RunContext failed")
	require.Equal(s.T(), want, got, "RunContext results differ from Run")

	_, wantErr := s.p4api.Run("nosuchcommand")
	_, gotErr := s.p4api.RunContext(ctx, "nosuchcommand")
	require.Error(s.T(), wantErr, "Run accepted an unknown command")
	require.Error(s.T(), gotErr, "RunContext accepted an unknown command")
	require.Equal(s.T(), wantErr.Error(), gotErr.Error(), "RunContext error differs from Run")
}

func (s *PerforceTestSuite) TestRunContextCompletesBeforeDeadline() {
	s.createClient()
	s.slowCommandTrigger("counters", 1)
	p, stop := s.connectOverTCP()
	defer stop()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	results, err := p.RunContext(ctx, "counters")

	require.NoError(s.T(), err, "RunContext reported a command that completed as cancelled")
	require.NotEmpty(s.T(), results, "Command returned no results")
}

func (s *PerforceTestSuite) TestRunContextCancelsRunningCommand() {
	s.createClient()
	s.slowCommandTrigger("counters", 3)
	p, stop := s.connectOverTCP()
	defer stop()

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := p.RunContext(ctx, "counters")
	require.ErrorIs(s.T(), err, context.DeadlineExceeded, "RunContext did not report the expired deadline")
	require.Less(s.T(), time.Since(start), 3*time.Second, "RunContext did not interrupt the running command")

	s.requireReconnectedAfterCancel(p, "RunContext was cancelled")
}

func (s *PerforceTestSuite) TestRunContextKeepsOutputReceivedBeforeCancellation() {
	s.createClient()
	const size = 16 << 20
	s.submitBinaryFile("cancel_print.bin", size)
	p, stop := s.connectOverTCP()
	defer stop()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p.SetHandler(&cancelContextOnBinaryHandler{cancel: cancel})
	defer p.SetHandler(nil)

	results, err := p.RunContext(ctx, "print", "-q", "//depot/cancel_print.bin")
	require.ErrorIs(s.T(), err, context.Canceled, "RunContext did not report the cancellation")
	received := 0
	for _, result := range results {
		if data, ok := result.(P4Data); ok {
			received += len(data)
		}
	}
	require.Greater(s.T(), received, 0, "Output received before cancellation was discarded")
	require.Less(s.T(), received, size, "RunContext did not interrupt the command")

	s.requireReconnectedAfterCancel(p, "RunContext was cancelled")
}

func (s *PerforceTestSuite) TestRunContextKeepsTheBreakSetBySetBreak() {
	s.createClient()
	s.slowCommandTrigger("counters", 3)
	p, stop := s.connectOverTCP()
	defer stop()

	keepAlive := &deadlineKeepAlive{deadline: time.Now().Add(time.Hour)}
	p.SetBreak(keepAlive)

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_, err := p.RunContext(ctx, "counters")
	require.ErrorIs(s.T(), err, context.DeadlineExceeded, "RunContext did not report the expired deadline")

	keepAlive.deadline = time.Now().Add(300 * time.Millisecond)
	start := time.Now()
	_, err = p.Run("counters")
	require.ErrorContains(s.T(), err, "Command cancelled", "RunContext removed the break set by SetBreak")
	require.Less(s.T(), time.Since(start), 3*time.Second, "The break set by SetBreak stopped interrupting commands")

	p.SetBreak(nil)
	s.requireReconnectedAfterCancel(p, "the break cancelled the command")
}

func (s *PerforceTestSuite) TestOutputHandlerCancelReconnects() {
	s.createClient()
	s.submitBinaryFile("handler_cancel.bin", 16<<20)
	p, stop := s.connectOverTCP()
	defer stop()

	p.SetHandler(&cancelOnBinaryHandler{})
	defer p.SetHandler(nil)
	_, err := p.Run("print", "-q", "//depot/handler_cancel.bin")
	require.ErrorContains(s.T(), err, "Command cancelled", "Run did not report the handler cancel")

	s.requireReconnectedAfterCancel(p, "the handler cancelled")
}

func (s *PerforceTestSuite) TestSetBreakCancelsRunningCommand() {
	s.createClient()
	s.slowCommandTrigger("counters", 3)
	p, stop := s.connectOverTCP()
	defer stop()

	p.SetBreak(&deadlineKeepAlive{deadline: time.Now().Add(300 * time.Millisecond)})
	start := time.Now()
	_, err := p.Run("counters")
	require.ErrorContains(s.T(), err, "Command cancelled", "Run did not report the break")
	require.Less(s.T(), time.Since(start), 3*time.Second, "SetBreak did not interrupt the running command")

	p.SetBreak(nil)
	s.requireReconnectedAfterCancel(p, "SetBreak cancelled the command")
}

func (s *PerforceTestSuite) TestSetBreakSetBeforeConnect() {
	s.createClient()
	s.slowCommandTrigger("counters", 3)
	p, stop := s.connectOverTCP()
	defer stop()
	_, err := p.Disconnect()
	require.NoError(s.T(), err, "Failed to disconnect")

	p.SetBreak(&deadlineKeepAlive{deadline: time.Now().Add(300 * time.Millisecond)})
	_, err = p.Connect()
	require.NoError(s.T(), err, "Failed to connect")
	start := time.Now()
	_, err = p.Run("counters")
	require.ErrorContains(s.T(), err, "Command cancelled", "A break set before Connect was ignored")
	require.Less(s.T(), time.Since(start), 3*time.Second, "A break set before Connect did not interrupt the command")
	p.SetBreak(nil)
}

func (s *PerforceTestSuite) TestSetBreakWorksWithOutputHandler() {
	s.createClient()
	s.slowCommandTrigger("counters", 3)
	p, stop := s.connectOverTCP()
	defer stop()

	p.SetBreak(&deadlineKeepAlive{deadline: time.Now().Add(300 * time.Millisecond)})
	p.SetHandler(&reportingStatHandler{})
	defer p.SetHandler(nil)
	start := time.Now()
	_, err := p.Run("counters")
	require.ErrorContains(s.T(), err, "Command cancelled", "Setting an output handler removed the break")
	require.Less(s.T(), time.Since(start), 3*time.Second, "SetBreak did not interrupt the command with an output handler set")
	p.SetBreak(nil)
}

func (s *PerforceTestSuite) TestSetBreakLetsCommandFinishWhileAlive() {
	s.createClient()
	s.slowCommandTrigger("counters", 1)
	p, stop := s.connectOverTCP()
	defer stop()

	keepAlive := &deadlineKeepAlive{deadline: time.Now().Add(time.Hour)}
	p.SetBreak(keepAlive)
	defer p.SetBreak(nil)
	results, err := p.Run("counters")
	require.NoError(s.T(), err, "SetBreak cancelled a command it should have let finish")
	require.NotEmpty(s.T(), results, "Command returned no results")
	require.Greater(s.T(), keepAlive.calls, 0, "IsAlive was never polled")
}

func (s *PerforceTestSuite) TestSetBreakNilRemovesTheBreak() {
	s.createClient()
	s.slowCommandTrigger("counters", 1)
	p, stop := s.connectOverTCP()
	defer stop()

	p.SetBreak(&deadlineKeepAlive{deadline: time.Now().Add(-time.Hour)})
	p.SetBreak(nil)
	results, err := p.Run("counters")

	require.NoError(s.T(), err, "SetBreak(nil) did not remove the break")
	require.NotEmpty(s.T(), results, "Command returned no results")
}

func (s *PerforceTestSuite) TestUntaggedFormIsReturnedInResults() {
	s.createClient()
	defer s.p4api.Close()

	s.p4api.SetTagged(false)
	defer s.p4api.SetTagged(true)

	res, err := s.p4api.Run("client", "-o")

	require.NoError(s.T(), err, "client -o returned an error")
	require.NotEmpty(s.T(), res, "Untagged form output was not returned to the caller")

	form, ok := res[0].(P4Data)
	require.True(s.T(), ok, "Untagged form output was not a P4Data string")
	require.Contains(s.T(), string(form), "Client:", "Form is missing the Client field")
	require.Contains(s.T(), string(form), "View:", "Form is missing the View field")
}

func (s *PerforceTestSuite) TestUntaggedFormReachesOutputHandler() {
	s.createClient()
	defer s.p4api.Close()

	h := &captureAllHandler{}
	s.p4api.SetHandler(h)
	defer s.p4api.SetHandler(nil)

	s.p4api.SetTagged(false)
	defer s.p4api.SetTagged(true)

	res, err := s.p4api.Run("client", "-o")

	require.NoError(s.T(), err, "client -o returned an error")
	require.NotEmpty(s.T(), h.textOutput, "Untagged form output never reached the output handler")
	require.Contains(s.T(), h.textOutput[0], "Client:", "Output handler did not receive the form")
	require.Empty(s.T(), res, "P4OUTPUTHANDLER_HANDLED did not suppress the result")
}
