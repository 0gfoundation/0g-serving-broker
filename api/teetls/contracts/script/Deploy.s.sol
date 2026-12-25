// SPDX-License-Identifier: MIT
pragma solidity 0.8.30;

import {TransparentUpgradeableProxy} from "@openzeppelin/contracts/proxy/transparent/TransparentUpgradeableProxy.sol";
import {TimelockController} from "@openzeppelin/contracts/governance/TimelockController.sol";
import {TeeTLSVendorRegistry} from "../src/TeeTLSVendorRegistry.sol";

interface VmDeploy {
    function envAddress(string calldata key) external view returns (address);
    function envUint(string calldata key) external view returns (uint256);
    function startBroadcast() external;
    function stopBroadcast() external;
}

contract Deploy {
    VmDeploy private constant vm = VmDeploy(address(uint160(uint256(keccak256("hevm cheat code")))));

    function run()
        external
        returns (TeeTLSVendorRegistry registry, address implementation, TimelockController timelock)
    {
        require(block.chainid == vm.envUint("EXPECTED_CHAIN_ID"), "unexpected chain");
        address publisher = vm.envAddress("PUBLISHER");
        address guardian = vm.envAddress("GUARDIAN");
        address governor = vm.envAddress("UPGRADE_GOVERNOR");
        require(publisher != address(0) && guardian != address(0) && governor != address(0), "zero role");
        require(publisher != guardian && governor != publisher && governor != guardian, "roles must be distinct");

        address[] memory operators = new address[](1);
        operators[0] = governor;
        vm.startBroadcast();
        // The governor proposes, cancels and executes. Only the timelock administers itself.
        timelock = new TimelockController(2 days, operators, operators, address(0));
        implementation = address(new TeeTLSVendorRegistry());
        registry = TeeTLSVendorRegistry(
            address(
                new TransparentUpgradeableProxy(
                    implementation,
                    address(timelock),
                    abi.encodeCall(TeeTLSVendorRegistry.initialize, (publisher, guardian))
                )
            )
        );
        vm.stopBroadcast();
    }
}
